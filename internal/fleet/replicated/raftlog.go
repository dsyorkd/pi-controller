package replicated

import (
	"bytes"

	"github.com/hashicorp/go-hclog"
)

// warnLogger is a logger for Raft that passes warnings and errors to warn and
// drops everything else.
func warnLogger(warn func(string)) hclog.Logger {
	return hclog.New(&hclog.LoggerOptions{
		Name:        "raft",
		Level:       hclog.Warn,
		Output:      warnWriter{warn},
		DisableTime: true,
	})
}

type warnWriter struct{ warn func(string) }

func (w warnWriter) Write(p []byte) (int, error) {
	if msg := string(bytes.TrimSpace(p)); msg != "" {
		w.warn(msg)
	}
	return len(p), nil
}
