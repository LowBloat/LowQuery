package app

import (
	"context"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/drivers"
	"github.com/LowBloat/LowQuery/internal/drivers/postgres"
	"github.com/LowBloat/LowQuery/internal/drivers/sqlite"
	"github.com/LowBloat/LowQuery/internal/model"
)

// openSession connects with the driver of the profile's engine.
func openSession(ctx context.Context, p model.ConnectionProfile, password *string) (drivers.Session, error) {
	switch p.Engine {
	case model.Postgres:
		return postgres.Connect(ctx, p, password)
	case model.SQLite:
		return sqlite.Connect(ctx, p)
	}
	return nil, apperr.Newf(apperr.Invalid, "This build of LowQuery does not connect to %s yet.", p.Engine)
}
