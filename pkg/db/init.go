package db

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/billing"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
	config_pkg "github.com/PrivateCaptcha/PrivateCaptcha/pkg/config"
	dbgen "github.com/PrivateCaptcha/PrivateCaptcha/pkg/db/generated"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/errgroup"
)

var (
	connectOnce          sync.Once
	globalPool           *pgxpool.Pool
	globalClickhouse     *sql.DB
	globalDBErr          error
	errConnectionTimeout = errors.New("connection timeout")
)

func Connect(ctx context.Context, cfg common.ConfigStore, timeout time.Duration, admin bool, metrics common.PlatformMetrics) (*pgxpool.Pool, *sql.DB, error) {
	if admin {
		return connectEx(ctx, cfg, timeout, true, metrics)
	}

	connectOnce.Do(func() {
		globalPool, globalClickhouse, globalDBErr = connectEx(ctx, cfg, timeout, false, metrics)
	})
	return globalPool, globalClickhouse, globalDBErr
}

func MigrateClickHouse(ctx context.Context, db *sql.DB, cfg common.ConfigStore, up bool) error {
	if db == nil {
		return nil
	}

	dbCfg := cfg.Get(common.ClickHouseDBKey)
	const migrationsTable = "private_captcha_migrations"

	return MigrateClickhouseEx(common.TraceContext(ctx, "clickhouse"), db, clickhouseMigrationsFS, dbCfg.Value(), migrationsTable, up)
}

func MigratePostgres(ctx context.Context, pool *pgxpool.Pool, cfg common.ConfigStore, planService billing.PlanService, up bool) error {
	const migrationTable = "private_captcha_migrations"

	migrateCtx := NewPostgresMigrateContext(ctx, cfg, planService)
	tplFS := NewTemplateFS(postgresMigrationsFS, migrateCtx)

	ctx = common.TraceContext(ctx, "postgres")
	if err := MigratePostgresEx(ctx, pool, tplFS, "migrations/postgres", migrationTable, up); err != nil || !up {
		return err
	}
	return backfillPropertyDomains(ctx, dbgen.New(pool))
}

// PostgreSQL has no built-in IDNA conversion. Resume incomplete backfills on migration retries.
func backfillPropertyDomains(ctx context.Context, q dbgen.Querier) error {
	var lastID int32
	for {
		rows, err := q.GetPropertyDomainsToNormalize(ctx, lastID)
		if err != nil || len(rows) == 0 {
			return err
		}
		params := &dbgen.BackfillPropertyDomainsParams{
			Ids:     make([]int32, len(rows)),
			Domains: make([]string, len(rows)),
		}
		for i, row := range rows {
			params.Ids[i] = row.ID
			params.Domains[i] = canonicalPropertyDomain(ctx, row.Domain)
		}
		if err := q.BackfillPropertyDomains(ctx, params); err != nil {
			return err
		}
		lastID = rows[len(rows)-1].ID
	}
}

func clickHouseUser(cfg common.ConfigStore, admin bool) string {
	if admin {
		if user := cfg.Get(common.ClickHouseAdminKey).Value(); len(user) > 0 {
			return user
		}
	}

	return cfg.Get(common.ClickHouseUserKey).Value()
}

func clickHousePassword(cfg common.ConfigStore, admin bool) string {
	if admin {
		if pwd := cfg.Get(common.ClickHouseAdminPasswordKey).Value(); len(pwd) > 0 {
			return pwd
		}
	}

	return cfg.Get(common.ClickHousePasswordKey).Value()
}

func connectEx(ctx context.Context, cfg common.ConfigStore, timeout time.Duration, admin bool, metrics common.PlatformMetrics) (pool *pgxpool.Pool, clickhouse *sql.DB, err error) {
	errs, ctx := errgroup.WithContext(ctx)

	errs.Go(func() error {
		opts := ClickHouseConnectOpts{
			Host:     cfg.Get(common.ClickHouseHostKey).Value(),
			Database: cfg.Get(common.ClickHouseDBKey).Value(),
			User:     clickHouseUser(cfg, admin),
			Password: clickHousePassword(cfg, admin),
			Port:     config_pkg.AsInt(cfg.Get(common.ClickHousePortKey), 9000),
			Verbose:  config_pkg.AsBool(cfg.Get(common.VerboseKey)),
		}

		if opts.Empty() && config_pkg.AsBool(cfg.Get(common.ClickHouseOptionalKey)) {
			slog.WarnContext(ctx, "Clickhouse connection variables are empty")
			return nil
		}

		clickhouse = connectClickhouse(ctx, opts)
		if perr := clickhouse.Ping(); perr != nil {
			clickhouse.Close()
			return perr
		}

		return nil
	})

	errs.Go(func() error {
		config, cerr := createPgxConfig(ctx, cfg, admin, metrics)
		if cerr != nil {
			return cerr
		}

		var perr error
		pool, perr = connectPostgres(ctx, config, timeout)
		if perr != nil {
			return perr
		}

		return nil
	})

	err = errs.Wait()

	return
}
