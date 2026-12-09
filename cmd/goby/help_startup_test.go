package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"os"
	"strings"
	"testing"
)

func captureStartupRun(t *testing.T, args []string) (stdout, stderr, logs string, runErr error) {
	t.Helper()
	output, err := os.CreateTemp(t.TempDir(), "help-output-")
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	errFile, err := os.CreateTemp(t.TempDir(), "help-stderr-")
	if err != nil {
		t.Fatal(err)
	}
	defer errFile.Close()
	previousArgs, previousOutput, previousErr := os.Args, os.Stdout, os.Stderr
	previousLogger, previousLogOutput, previousFlags := slog.Default(), log.Writer(), log.Flags()
	defer func() {
		os.Args, os.Stdout, os.Stderr = previousArgs, previousOutput, previousErr
		slog.SetDefault(previousLogger)
		log.SetOutput(previousLogOutput)
		log.SetFlags(previousFlags)
	}()
	os.Args, os.Stdout, os.Stderr = append([]string{"goby"}, args...), output, errFile
	var logBuf bytes.Buffer
	runErr = run(slog.NewJSONHandler(&logBuf, nil))
	readAll := func(f *os.File) string {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(f)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	return readAll(output), readAll(errFile), logBuf.String(), runErr
}

func TestStartupHelpAndVersionDoNotRequireServiceConfiguration(t *testing.T) {
	for _, configuration := range []struct{ name, database, cookie string }{
		{"missing database", "", "true"},
		{"invalid service option", "postgres://invalid.example/goby", "invalid"},
	} {
		t.Run(configuration.name, func(t *testing.T) {
			t.Setenv("GOBY_DATABASE_URL", configuration.database)
			t.Setenv("GOBY_COOKIE_SECURE", configuration.cookie)
			for _, args := range [][]string{{"help"}, {"--help"}, {"-h"}} {
				t.Run(strings.Join(args, " "), func(t *testing.T) {
					stdout, stderr, logs, err := captureStartupRun(t, args)
					if err != nil || stdout != cliHelp || stderr != "" || logs != "" {
						t.Fatalf("static help depended on service startup: error=%v stdout=%q stderr=%q logs=%q", err, stdout, stderr, logs)
					}
				})
			}
			wantVersion := fmt.Sprintf("goby %s\n", version)
			for _, args := range [][]string{{"version"}, {"--version"}, {"-v"}} {
				t.Run(strings.Join(args, " "), func(t *testing.T) {
					stdout, stderr, logs, err := captureStartupRun(t, args)
					if err != nil || stdout != wantVersion || stderr != "" || logs != "" {
						t.Fatalf("static version depended on service startup: error=%v stdout=%q stderr=%q logs=%q", err, stdout, stderr, logs)
					}
				})
			}
		})
	}
}

func TestStartupRejectsUnknownArgumentsAsSafeCLIError(t *testing.T) {
	t.Setenv("GOBY_DATABASE_URL", "")
	for _, args := range [][]string{{"recovery", "status"}, {"backup", "list"}, {"help", "extra"}, {"serve", "extra"}, {"unknown"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			stdout, stderr, logs, err := captureStartupRun(t, args)
			if !errors.Is(err, errCLIInput) || stdout != "" || stderr != errCLIInput.Error()+"\n" || logs != "" {
				t.Fatalf("unexpected result for unknown args %v: err=%v stdout=%q stderr=%q logs=%q", args, err, stdout, stderr, logs)
			}
		})
	}
}

func TestStartupServeStillRequiresValidConfiguration(t *testing.T) {
	t.Setenv("GOBY_DATABASE_URL", "")
	t.Setenv("GOBY_COOKIE_SECURE", "true")
	for _, args := range [][]string{nil, {"serve"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			stdout, stderr, logs, err := captureStartupRun(t, args)
			if err == nil || stdout != "" || stderr != "" || !strings.Contains(logs, "server.stopped") {
				t.Fatalf("serve bypassed configuration: error=%v stdout=%q stderr=%q logs=%q", err, stdout, stderr, logs)
			}
		})
	}
}

func TestStartupHelpReportsOutputFailure(t *testing.T) {
	t.Setenv("GOBY_DATABASE_URL", "")
	output, err := os.CreateTemp(t.TempDir(), "closed-help-output-")
	if err != nil {
		t.Fatal(err)
	}
	if err := output.Close(); err != nil {
		t.Fatal(err)
	}
	diagnostic, err := os.CreateTemp(t.TempDir(), "help-diagnostic-")
	if err != nil {
		t.Fatal(err)
	}
	defer diagnostic.Close()
	previousArgs, previousOutput, previousError := os.Args, os.Stdout, os.Stderr
	previousLogger, previousLogOutput, previousFlags := slog.Default(), log.Writer(), log.Flags()
	defer func() {
		os.Args, os.Stdout, os.Stderr = previousArgs, previousOutput, previousError
		slog.SetDefault(previousLogger)
		log.SetOutput(previousLogOutput)
		log.SetFlags(previousFlags)
	}()
	os.Args, os.Stdout, os.Stderr = []string{"goby", "--help"}, output, diagnostic
	var logs bytes.Buffer
	runErr := run(slog.NewJSONHandler(&logs, nil))
	if runErr == nil || logs.Len() != 0 {
		t.Fatalf("failed help write did not remain a CLI error: error=%v logs=%q", runErr, logs.String())
	}
	if _, err := diagnostic.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(diagnostic)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != safeCLIError(runErr).Error()+"\n" || strings.Contains(string(data), output.Name()) {
		t.Fatalf("failed help write lost its safe diagnostic: %q", data)
	}
}
