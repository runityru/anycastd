package tcp_connect

import (
	"context"
	"encoding/json"
	"net"
	"time"

	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"

	"github.com/runityru/anycastd/checkers"
)

var _ checkers.Checker = (*tcp_connect)(nil)

type dialFn func(ctx context.Context, network, address string) (net.Conn, error)

type tcp_connect struct {
	address  string
	tries    uint8
	interval time.Duration
	timeout  time.Duration

	dial dialFn
}

const checkName = "tcp_connect"

func init() {
	checkers.MustRegister(checkName, NewFromSpec)
}

func New(s spec) (checkers.Checker, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}

	timeout := s.Timeout.TimeDuration()

	return &tcp_connect{
		address:  s.Address,
		tries:    s.Tries,
		interval: s.Interval.TimeDuration(),
		timeout:  timeout,

		dial: (&net.Dialer{Timeout: timeout}).DialContext,
	}, nil
}

func NewFromSpec(in json.RawMessage) (checkers.Checker, error) {
	s := spec{}
	if err := json.Unmarshal(in, &s); err != nil {
		return nil, err
	}

	return New(s)
}

func (c *tcp_connect) Kind() string {
	return checkName
}

// Check succeeds as soon as one TCP connection to the address is established
// (and immediately closed). It fails when none of the tries succeeded.
func (c *tcp_connect) Check(ctx context.Context) error {
	var lastErr error
	for i := 0; i < int(c.tries); i++ {
		log.WithFields(log.Fields{
			"check":   checkName,
			"attempt": i + 1,
		}).Tracef("running check")

		err := c.check(ctx)
		if err == nil {
			return nil
		}

		lastErr = err
		log.WithFields(log.Fields{
			"check":   checkName,
			"attempt": i + 1,
		}).Infof("error received: %s", err)

		if i == int(c.tries)-1 {
			break
		}

		select {
		case <-ctx.Done():
			return errors.Wrap(ctx.Err(), "check interrupted")
		case <-time.After(c.interval):
		}
	}

	return errors.Errorf(
		"check failed: %d tries with %s interval; last error: `%s`",
		c.tries, c.interval, lastErr.Error(),
	)
}

func (c *tcp_connect) check(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	conn, err := c.dial(ctx, "tcp", c.address)
	if err != nil {
		return err
	}

	return conn.Close()
}
