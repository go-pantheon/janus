package service

import (
	"context"
	"errors"
	"io"
	"os"
	"syscall"
	"time"

	"github.com/go-pantheon/fabrica-kit/xerrors"
	"github.com/go-pantheon/fabrica-net/xnet"
	"github.com/go-pantheon/janus/app/gate/internal/router"
	"github.com/redis/go-redis/v9"
)

// RegisterPublication is called once after the handshake has become current.
// A lost response must never cause a second unconditional registration.
func (s *Service) RegisterPublication(ctx context.Context, ss xnet.Session) error {
	return s.publishRoute(ctx, ss, false)
}

func (s *Service) publishRoute(ctx context.Context, ss xnet.Session, renew bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.checkSession(ss); err != nil {
		return err
	}
	if s.gateRT == nil || s.gateRT.RouteTable == nil {
		return errors.New("route table is nil")
	}
	write, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var err error
	if renew {
		err = router.RenewRouteTable(write, s.gateRT, ss.Color(), ss.UID())
	} else {
		err = router.AddRouteTable(write, s.gateRT, ss.Color(), ss.UID())
	}
	if cause := ctx.Err(); cause != nil {
		return cause
	}
	if retired := s.checkSession(ss); retired != nil {
		return retired
	}
	if err == nil || !limitedPublication(err, renew) {
		return err
	}
	s.logger.WarnContext(ctx, "public gateway publication limited", "renewal", renew)
	return nil
}

func limitedPublication(err error, renew bool) bool {
	var rejected redis.Error
	switch {
	case errors.As(err, &rejected), errors.Is(err, xerrors.ErrRouteTableValueNotSame), errors.Is(err, context.Canceled):
		return false
	case errors.Is(err, xerrors.ErrRouteTableNotFound):
		return renew
	default:
		return errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
			errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ETIMEDOUT) ||
			errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.EHOSTUNREACH) || errors.Is(err, syscall.ENETUNREACH)
	}
}
