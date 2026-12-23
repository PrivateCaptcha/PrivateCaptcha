package db

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"time"

	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
	dbgen "github.com/PrivateCaptcha/PrivateCaptcha/pkg/db/generated"
	"github.com/jackc/pgx/v5"
)

var errTransactionCache = errors.New("cache is not supported during transaction")

type BusinessStoreImpl struct {
	querier        dbgen.Querier
	cache          common.Cache[CacheKey, any]
	serviceDomains []string
}

type txCacheArg struct {
	item    any
	ttl     time.Duration
	refresh time.Duration
}

type TxCache struct {
	cache   common.Cache[CacheKey, any]
	set     map[CacheKey]*txCacheArg
	del     map[CacheKey]struct{}
	missing map[CacheKey]struct{}
}

func NewTxCache(cache common.Cache[CacheKey, any]) *TxCache {
	return &TxCache{
		cache:   cache,
		set:     make(map[CacheKey]*txCacheArg),
		del:     make(map[CacheKey]struct{}),
		missing: make(map[CacheKey]struct{}),
	}
}

var _ common.Cache[CacheKey, any] = (*TxCache)(nil)

func (c *TxCache) LoadFrom(context.Context, io.Reader, time.Duration) error { return nil }
func (c *TxCache) SaveTo(context.Context, io.Writer, int) error             { return nil }

func (c *TxCache) HitRatio() float64 { return 0.0 }
func (c *TxCache) Missing() any {
	if c.cache != nil {
		return c.cache.Missing()
	}
	return nil
}
func (c *TxCache) Clear() {
	c.set = make(map[CacheKey]*txCacheArg)
	c.del = make(map[CacheKey]struct{})
	c.missing = make(map[CacheKey]struct{})
}
func (c *TxCache) GetWithRefresh(_ context.Context, _ CacheKey) (any, bool, error) {
	return nil, false, errTransactionCache
}
func (c *TxCache) Get(ctx context.Context, key CacheKey) (any, error) {
	if c.cache != nil {
		return c.cache.Get(ctx, key)
	}

	return nil, errTransactionCache
}
func (c *TxCache) GetEx(ctx context.Context, key CacheKey, loader common.CacheLoader[CacheKey, any]) (any, error) {
	v, err := loader.Load(ctx, key)
	if err != nil {
		return nil, err
	}
	if (c.cache != nil) && (v == c.cache.Missing()) {
		_ = c.SetMissing(ctx, key)
		return nil, ErrNegativeCacheHit
	}
	return v, nil
}
func (c *TxCache) SetMissing(ctx context.Context, key CacheKey) error {
	c.missing[key] = struct{}{}
	return nil
}
func (c *TxCache) Set(ctx context.Context, key CacheKey, t any) error {
	c.set[key] = &txCacheArg{item: t}
	return nil
}
func (c *TxCache) SetEx(ctx context.Context, key CacheKey, t any, ttl, refresh time.Duration) error {
	c.set[key] = &txCacheArg{item: t, ttl: ttl, refresh: refresh}
	return nil
}
func (c *TxCache) SetTTL(ctx context.Context, key CacheKey, ttl time.Duration) error {
	if item, ok := c.set[key]; ok {
		item.ttl = ttl
		return nil
	}
	return ErrRecordNotFound
}
func (c *TxCache) SetIfAbsent(ctx context.Context, key CacheKey, t any) error {
	if _, ok := c.set[key]; !ok {
		c.set[key] = &txCacheArg{item: t}
		return nil
	}
	return ErrRecordNotFound
}
func (c *TxCache) SetRefresh(ctx context.Context, key CacheKey, refresh time.Duration) error {
	if item, ok := c.set[key]; ok {
		item.refresh = refresh
		return nil
	}
	return ErrRecordNotFound
}
func (c *TxCache) Delete(ctx context.Context, key CacheKey) bool {
	c.del[key] = struct{}{}
	return true
}

func (c *TxCache) Commit(ctx context.Context) {
	if c.cache == nil {
		return
	}

	for key := range c.del {
		if deleted := c.cache.Delete(ctx, key); !deleted {
			slog.WarnContext(ctx, "Cache item to delete was not found", "key", key)
		}
	}

	for key := range c.missing {
		if err := c.cache.SetMissing(ctx, key); err != nil {
			slog.ErrorContext(ctx, "Failed to set missing in cache", "key", key, common.ErrAttr(err))
		}
	}

	for key, value := range c.set {
		var err error
		if (value.ttl > 0) || (value.refresh > 0) {
			ttl := DefaultCacheTTL
			if value.ttl > 0 {
				ttl = value.ttl
			}
			refresh := defaultCacheRefresh
			if value.refresh > 0 {
				refresh = value.refresh
			}
			err = c.cache.SetEx(ctx, key, value.item, ttl, refresh)
		} else {
			err = c.cache.Set(ctx, key, value.item)
		}
		if err != nil {
			slog.ErrorContext(ctx, "Failed to set in cache", "key", key, common.ErrAttr(err))
		}
	}
}

func (impl *BusinessStoreImpl) RetrieveFromCache(ctx context.Context, key string) ([]byte, error) {
	if len(key) == 0 {
		return nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	data, err := impl.querier.GetCachedByKey(ctx, key)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrCacheMiss
	} else if err != nil {
		slog.ErrorContext(ctx, "Failed to read from cache", "key", key, common.ErrAttr(err))
		return nil, err
	}

	return data, nil
}

func (impl *BusinessStoreImpl) StoreInCache(ctx context.Context, key string, data []byte, ttl time.Duration) error {
	if (len(key) == 0) || (len(data) == 0) || (ttl == 0) {
		return ErrInvalidInput
	}

	if impl.querier == nil {
		return ErrMaintenance
	}

	affected, err := impl.querier.CreateCache(ctx, &dbgen.CreateCacheParams{
		Key:     key,
		Value:   data,
		Column3: ttl,
	})
	if err != nil {
		slog.ErrorContext(ctx, "Failed to write to cache", "key", key, common.ErrAttr(err))
		return err
	}

	slog.Log(ctx, common.LevelTrace, "Wrote to cache", "key", key, "affected", affected)

	return nil
}

func (impl *BusinessStoreImpl) ping(ctx context.Context) error {
	if impl.querier == nil {
		return ErrMaintenance
	}

	v, err := impl.querier.Ping(ctx)
	if err != nil {
		return err
	}
	slog.Log(ctx, common.LevelTrace, "Pinged Postgres", "result", v)
	return nil
}

func (impl *BusinessStoreImpl) DeleteExpiredCache(ctx context.Context) error {
	if impl.querier == nil {
		return ErrMaintenance
	}

	affected, err := impl.querier.DeleteExpiredCache(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to delete expired cache", common.ErrAttr(err))
		return err
	}

	slog.Log(ctx, common.LevelTrace, "Deleted expired cache", "affected", affected)

	return nil
}

func (impl *BusinessStoreImpl) DeleteDeletedRecords(ctx context.Context, before time.Time) error {
	if before.IsZero() {
		return ErrInvalidInput
	}

	if impl.querier == nil {
		return ErrMaintenance
	}

	affected, err := impl.querier.DeleteDeletedRecords(ctx, Timestampz(before))
	if err != nil {
		slog.ErrorContext(ctx, "Failed to cleanup deleted records", "before", before, common.ErrAttr(err))
		return err
	}

	slog.InfoContext(ctx, "Cleaned up deleted records", "before", before, "affected", affected)

	return nil
}
