package fixtures

import "embed"

// FS embeds the canonical channel-e2e and harness-e2e-echo Lua fixture plugins.
//
//go:embed channel/* harness/*
var FS embed.FS
