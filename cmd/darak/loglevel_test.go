package main

import (
	"bytes"
	"log"
	"log/slog"
	"strings"
	"testing"
)

// logsAt is which of the four levels are written at the level a flag says.
func logsAt(t *testing.T, level string) string {
	t.Helper()
	var b bytes.Buffer
	flags := log.Flags()
	log.SetFlags(0)
	was := log.Writer()
	log.SetOutput(&b)
	before := slog.SetLogLoggerLevel(slog.LevelInfo)
	defer func() { log.SetFlags(flags); log.SetOutput(was); slog.SetLogLoggerLevel(before) }()

	if err := setLogLevel(level); err != nil {
		t.Errorf("%q: %v", level, err)
	}
	slog.Debug("a")
	slog.Info("b")
	slog.Warn("c")
	slog.Error("d")
	return b.String()
}

// The lines are what they always were; only which of them there are changes.
func TestTheLogLevelReachesTheLogger(t *testing.T) {
	all := []string{"DEBUG a\n", "INFO b\n", "WARN c\n", "ERROR d\n"}
	for i, level := range []string{"debug", "info", "warn", "error"} {
		if got, want := logsAt(t, level), strings.Join(all[i:], ""); got != want {
			t.Errorf("at %s, logged %q; want %q", level, got, want)
		}
	}
}

// slog itself reads more than these four, and somebody who typed one of the
// others meant something by it that nothing here would do.
func TestAnUnknownLogLevelIsRefused(t *testing.T) {
	for _, level := range []string{"", "verbose", "DEBUG", "info+2", "-4"} {
		err := setLogLevel(level)
		if err == nil {
			t.Errorf("%q was taken", level)
			slog.SetLogLoggerLevel(slog.LevelInfo)
			continue
		}
		for _, v := range []string{"debug", "info", "warn", "error"} {
			if !strings.Contains(err.Error(), v) {
				t.Errorf("%q: %v; want it to name %s", level, err, v)
			}
		}
	}
}
