package fixtures

import "embed"

// FS embeds the canonical e2e-channel and e2e-harness Lua fixture plugins.
//
//go:embed channel/* harness/*
var FS embed.FS
