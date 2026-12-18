package main

import (
	"fmt"
	"strings"
	"time"

	log "github.com/sirupsen/logrus"
)

const (
	logFormatText = "text"
	logFormatJSON = "json"
)

// newLogFormatter returns the logrus formatter matching the LOG_FORMAT
// environment variable value ("text" or "json", case-insensitive).
func newLogFormatter(format string) (log.Formatter, error) {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case logFormatText:
		return &log.TextFormatter{FullTimestamp: true}, nil
	case logFormatJSON:
		return &log.JSONFormatter{TimestampFormat: time.RFC3339Nano}, nil
	default:
		return nil, fmt.Errorf("unsupported LOG_FORMAT %q (expected %q or %q)", format, logFormatText, logFormatJSON)
	}
}
