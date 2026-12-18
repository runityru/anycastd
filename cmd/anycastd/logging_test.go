package main

import (
	"bytes"
	"encoding/json"
	"testing"

	log "github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

func TestNewLogFormatter(t *testing.T) {
	t.Run("text", func(t *testing.T) {
		for _, in := range []string{"text", "TEXT", " Text "} {
			f, err := newLogFormatter(in)
			require.NoError(t, err)
			tf, ok := f.(*log.TextFormatter)
			require.True(t, ok)
			require.True(t, tf.FullTimestamp)
		}
	})

	t.Run("json", func(t *testing.T) {
		for _, in := range []string{"json", "JSON"} {
			f, err := newLogFormatter(in)
			require.NoError(t, err)
			require.IsType(t, &log.JSONFormatter{}, f)
		}
	})

	t.Run("unsupported", func(t *testing.T) {
		f, err := newLogFormatter("xml")
		require.Error(t, err)
		require.Nil(t, f)
		require.Contains(t, err.Error(), "LOG_FORMAT")
	})
}

func TestJSONFormatterOutput(t *testing.T) {
	f, err := newLogFormatter("json")
	require.NoError(t, err)

	var buf bytes.Buffer
	l := &log.Logger{Out: &buf, Formatter: f, Hooks: make(log.LevelHooks), Level: log.InfoLevel}
	l.WithField("service", "http").Info("hello")

	var out map[string]any
	require.NoError(t, json.Unmarshal(buf.Bytes(), &out))
	require.Equal(t, "hello", out["msg"])
	require.Equal(t, "info", out["level"])
	require.Equal(t, "http", out["service"])
	require.Contains(t, out, "time")
}
