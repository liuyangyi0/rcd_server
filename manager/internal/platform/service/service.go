package service

import (
	"context"
	"errors"
)

const (
	Name        = "RcdManager"
	DisplayName = "RCD OPC Manager"
)

type Runner func(context.Context) error
type ReadyRunner func(ctx context.Context, ready func()) error

var ErrUnsupported = errors.New("Windows service management is unsupported on this platform")
