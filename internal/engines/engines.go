// Package engines opens a session with the driver of a profile's engine.
package engines

import (
	"context"

	"github.com/LowBloat/LowQuery/internal/apperr"
	"github.com/LowBloat/LowQuery/internal/drivers"
	"github.com/LowBloat/LowQuery/internal/drivers/cassandra"
	"github.com/LowBloat/LowQuery/internal/drivers/clickhouse"
	"github.com/LowBloat/LowQuery/internal/drivers/mongodb"
	"github.com/LowBloat/LowQuery/internal/drivers/mysql"
	"github.com/LowBloat/LowQuery/internal/drivers/oracle"
	"github.com/LowBloat/LowQuery/internal/drivers/postgres"
	"github.com/LowBloat/LowQuery/internal/drivers/redis"
	"github.com/LowBloat/LowQuery/internal/drivers/sqlite"
	"github.com/LowBloat/LowQuery/internal/drivers/sqlserver"
	"github.com/LowBloat/LowQuery/internal/model"
)

// Open connects with the driver of the profile's engine.
func Open(ctx context.Context, p model.ConnectionProfile, password *string) (drivers.Session, error) {
	// Each case returns through a typed variable so a nil *Session never
	// becomes a non-nil interface.
	switch p.Engine {
	case model.Postgres:
		return wrap(postgres.Connect(ctx, p, password))
	case model.SQLite:
		return wrap(sqlite.Connect(ctx, p))
	case model.Oracle:
		return wrap(oracle.Connect(ctx, p, password))
	case model.MySQL, model.MariaDB:
		return wrap(mysql.Connect(ctx, p, password))
	case model.SQLServer:
		return wrap(sqlserver.Connect(ctx, p, password))
	case model.Redis:
		return wrap(redis.Connect(ctx, p, password))
	case model.Cassandra:
		return wrap(cassandra.Connect(ctx, p, password))
	case model.ClickHouse:
		return wrap(clickhouse.Connect(ctx, p, password))
	case model.MongoDB:
		return wrap(mongodb.Connect(ctx, p, password))
	}
	return nil, apperr.Newf(apperr.Invalid, "This build of LowQuery does not connect to %s yet.", p.Engine)
}

func wrap[S drivers.Session](s S, err error) (drivers.Session, error) {
	if err != nil {
		return nil, err
	}
	return s, nil
}
