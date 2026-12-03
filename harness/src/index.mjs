import { spawn, spawnSync } from 'node:child_process';
import { once } from 'node:events';
import { mkdir, rm } from 'node:fs/promises';
import http from 'node:http';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { restoreCache, saveCache } from '@actions/cache';

function input(name, fallback = '') {
  const key = `INPUT_${name.replace(/ /g, '_').toUpperCase()}`;
  const hyphenKey = `INPUT_${name.toUpperCase()}`;
  const val = process.env[key] ?? process.env[hyphenKey] ?? fallback;
  return String(val).trim();
}

const pluginDir = path.resolve(input('plugin-dir', '.'));
const profile = input('profile', '');
const scenario = input('scenario', '');
const skipScenarios = input('skip-scenarios', '');
const model = input('model', '');
const bcnBin = input('bcn-bin', '');
const artifactsRoot = path.resolve(input('artifacts-dir', '.artifacts'));
const usePrefixCache = input('use-prefix-cache', 'true').toLowerCase() !== 'false';

if (!scenario) {
  console.error('ERROR: scenario input is required');
  process.exit(1);
}
if (!model) {
  console.error('ERROR: model input is required');
  process.exit(1);
}

const here = path.dirname(fileURLToPath(import.meta.url));
// dist/index.mjs -> harness/dist -> harness -> repo root
const actionRoot = path.resolve(here, '..', '..');
const scriptsDir = path.join(actionRoot, 'harness', 'scripts');

const binExt = process.platform === 'win32' ? '.exe' : '';
const runnerBin = path.join(os.tmpdir(), `bcn-harness-acceptance-${process.pid}${binExt}`);

const buildRes = spawnSync('go', ['build', '-o', runnerBin, './cmd/bcn-harness-acceptance'], {
  cwd: actionRoot,
  stdio: 'inherit',
});
if (buildRes.status !== 0) {
  process.exit(buildRes.status ?? 1);
}

const e2eArtifacts = path.join(artifactsRoot, 'e2e');
await mkdir(e2eArtifacts, { recursive: true });

const runnerArgs = [
  '--plugin-dir', pluginDir,
  '--scenario', scenario,
  '--model', model,
  '--artifacts', e2eArtifacts,
  '--repo-root', actionRoot,
];
if (profile) runnerArgs.push('--profile', profile);
if (skipScenarios) runnerArgs.push('--skip-scenarios', skipScenarios);
if (bcnBin) runnerArgs.push('--bcn-bin', bcnBin);

async function cleanupBin() {
  await rm(runnerBin, { force: true }).catch(() => {});
}

if (!usePrefixCache || process.platform !== 'linux') {
  try {
    const child = spawn(runnerBin, runnerArgs, { stdio: 'inherit' });
    const [code] = await once(child, 'exit');
    process.exitCode = code ?? 1;
  } finally {
    await cleanupBin();
  }
} else {
  // Keep model-visible workspace, CLI home, and MCP paths deterministic across runs
  // so llama.cpp exact KV prefix caching restores prefix.bin instead of cold-warming.
  // /tmp/bcn-harness-e2e also stays well under the Linux 108-byte Unix socket limit for bcn.sock.
  runnerArgs.push('--runtime-dir', '/tmp/bcn-harness-e2e');

  const preheatDir = path.join(artifactsRoot, 'preheat');
  const cacheDir = path.join(artifactsRoot, 'prefix-cache');
  const resourcesLog = path.join(artifactsRoot, 'gateway-resources.jsonl');
  await mkdir(preheatDir, { recursive: true });
  await mkdir(cacheDir, { recursive: true });

  const sockPath = path.join(preheatDir, 'cache.sock');
  await rm(sockPath, { force: true }).catch(() => {});

  // Keep Actions runtime cache credentials inside this Node24 action, outside the model proxy.
  const server = http.createServer(async (request, response) => {
    const chunks = [];
    for await (const chunk of request) chunks.push(chunk);
    try {
      const { key } = JSON.parse(Buffer.concat(chunks));
      const identity = `llama-prefix-${process.env.RUNNER_OS || 'Linux'}-${key}`;
      if (request.url === '/restore') {
        let restored = false;
        try {
          const hit = await restoreCache([cacheDir], identity);
          restored = hit === identity;
        } catch (err) {
          console.warn(`prefix-cache restore skipped: ${err?.message || err}`);
        }
        response.end(JSON.stringify({ restored }));
      } else {
        let cacheId = -1;
        try {
          cacheId = await saveCache([cacheDir], identity);
        } catch (err) {
          // Parallel matrix runs may race to save the same prefix key; ignore duplicate save failures.
          console.warn(`prefix-cache save skipped: ${err?.message || err}`);
        }
        response.end(JSON.stringify({ cache_id: cacheId }));
      }
    } catch (err) {
      response.writeHead(400);
      response.end(JSON.stringify({ error: String(err?.message || err) }));
    }
  });
  server.listen(sockPath);
  await once(server, 'listening');

  try {
    const child = spawn(
      'python3',
      [
        '-u',
        path.join(scriptsDir, 'gateway_acceptance.py'),
        '--output', preheatDir,
        '--cache-dir', cacheDir,
        '--',
        'python3',
        '-u',
        path.join(scriptsDir, 'gateway_resources.py'),
        resourcesLog,
        runnerBin,
        ...runnerArgs,
      ],
      { stdio: 'inherit' },
    );
    const [code] = await once(child, 'exit');
    process.exitCode = code ?? 1;
  } finally {
    await new Promise(resolve => server.close(resolve));
    await cleanupBin();
  }
}
