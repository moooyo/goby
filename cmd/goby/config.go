package main

import (
	"log/slog"

	nodecfg "github.com/moooyo/goby/cmd/goby/internal/config"
)

const (
	defaultTranscodeGridMS = nodecfg.DefaultTranscodeGridMS
	minSecretBytes         = nodecfg.MinSecretBytes
)

// Config holds runtime settings for the single-instance goby server.
type Config = nodecfg.Config

// LoadConfigFromEnv reads goby configuration from process environment variables.
func LoadConfigFromEnv() (Config, error) { return nodecfg.LoadFromEnv() }

// LoadConfig reads goby configuration using the provided environment lookup function.
func LoadConfig(getenv func(string) string) (Config, error) { return nodecfg.Load(getenv) }

func parseSlogLevel(raw string) slog.Level { return nodecfg.ParseSlogLevel(raw) }
