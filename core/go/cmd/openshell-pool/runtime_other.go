//go:build !linux

package main

import (
	"context"
	"sync/atomic"

	"github.com/jackc/pgx/v5/pgxpool"
	service "github.com/octogee-ai/octogee-cloud/core/go/openshellservice"
)

func (config) runRuntime(context.Context, *pgxpool.Pool, *service.Service, *atomic.Pointer[meterProbe]) error {
	return errRuntime
}
