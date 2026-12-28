package tcp_connect

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"testing"
	"time"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"
	th "github.com/teran/go-time"
)

func validSpec(addr string) spec {
	return spec{
		Address:  addr,
		Tries:    3,
		Interval: th.Duration(time.Millisecond),
		Timeout:  th.Duration(time.Second),
	}
}

func TestSpec(t *testing.T) {
	r := require.New(t)

	data, err := os.ReadFile("testdata/spec.json")
	r.NoError(err)

	c, err := NewFromSpec(json.RawMessage(data))
	r.NoError(err)
	r.Equal("tcp_connect", c.Kind())

	tc := c.(*tcp_connect)
	r.Equal("127.0.0.1:8080", tc.address)
	r.Equal(uint8(3), tc.tries)
	r.Equal(300*time.Millisecond, tc.interval)
	r.Equal(3*time.Second, tc.timeout)
}

func TestSpecValidation(t *testing.T) {
	for name, s := range map[string]spec{
		"empty":       {},
		"no address":  {Tries: 1, Interval: 1, Timeout: 1},
		"no port":     {Address: "127.0.0.1", Tries: 1, Interval: 1, Timeout: 1},
		"no tries":    {Address: "127.0.0.1:80", Interval: 1, Timeout: 1},
		"no interval": {Address: "127.0.0.1:80", Tries: 1, Timeout: 1},
		"no timeout":  {Address: "127.0.0.1:80", Tries: 1, Interval: 1},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := New(s)
			require.Error(t, err)
		})
	}
}

func TestNewFromSpecInvalidJSON(t *testing.T) {
	_, err := NewFromSpec(json.RawMessage(`{`))
	require.Error(t, err)
}

func TestCheckRealListener(t *testing.T) {
	r := require.New(t)

	l, err := net.Listen("tcp", "127.0.0.1:0")
	r.NoError(err)

	c, err := New(validSpec(l.Addr().String()))
	r.NoError(err)

	r.NoError(c.Check(context.Background()))

	// Once the listener is closed the port refuses connections.
	r.NoError(l.Close())
	r.Error(c.Check(context.Background()))
}

func TestCheckRetriesUntilSuccess(t *testing.T) {
	r := require.New(t)

	c, err := New(validSpec("127.0.0.1:1"))
	r.NoError(err)

	calls := 0
	c.(*tcp_connect).dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		calls++
		r.Equal("tcp", network)
		r.Equal("127.0.0.1:1", address)
		if calls < 3 {
			return nil, errors.New("connection refused")
		}
		client, server := net.Pipe()
		_ = server.Close()
		return client, nil
	}

	r.NoError(c.Check(context.Background()))
	r.Equal(3, calls)
}

func TestCheckFailsAfterAllTries(t *testing.T) {
	r := require.New(t)

	c, err := New(validSpec("127.0.0.1:1"))
	r.NoError(err)

	calls := 0
	c.(*tcp_connect).dial = func(context.Context, string, string) (net.Conn, error) {
		calls++
		return nil, errors.New("connection refused")
	}

	err = c.Check(context.Background())
	r.Error(err)
	r.Contains(err.Error(), "3 tries")
	r.Contains(err.Error(), "connection refused")
	r.Equal(3, calls)
}

func TestCheckContextCancelled(t *testing.T) {
	r := require.New(t)

	s := validSpec("127.0.0.1:1")
	s.Interval = th.Duration(time.Hour)
	c, err := New(s)
	r.NoError(err)

	c.(*tcp_connect).dial = func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("connection refused")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	err = c.Check(ctx)
	r.Error(err)
	r.Contains(err.Error(), "interrupted")
	r.Less(time.Since(start), time.Minute)
}
