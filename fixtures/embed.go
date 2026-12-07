package fixtures

import "embed"

// FS embeds the canonical e2e-channel, e2e-harness and e2e-audit-tap Lua fixture plugins.
//
//go:embed channel/* harness/* starlink/*
var FS embed.FS
