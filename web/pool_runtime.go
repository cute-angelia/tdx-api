package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/injoyai/tdx"
	"github.com/injoyai/tdx/protocol"
)

const (
	defaultTDXPoolSize  = 6
	minTDXPoolSize      = 2
	maxTDXPoolSize      = 16
	quoteCacheTTL       = 2 * time.Second
	indexCacheTTL       = 3 * time.Second
	klineCacheTTL       = 5 * time.Second
	maxShortCacheItems  = 512
)

func resolvePoolSize() int {
	raw := strings.TrimSpace(os.Getenv("ENV_TDX_POOL_SIZE"))
	if raw == "" {
		return defaultTDXPoolSize
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return defaultTDXPoolSize
	}
	if v < minTDXPoolSize {
		return minTDXPoolSize
	}
	if v > maxTDXPoolSize {
		return maxTDXPoolSize
	}
	return v
}

// doWithTDXPool 通过多连接池执行 TDX 请求；若连接池繁忙或单节点异常，自动换连接重试 1 次。
func doWithTDXPool(ctx context.Context, fn func(c *tdx.Client) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if manager != nil && manager.Pool != nil {
		var lastErr error
		for attempt := 0; attempt < 2; attempt++ {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			err := manager.Pool.DoContext(ctx, fn)
			if err == nil {
				return nil
			}
			lastErr = err
		}
		return lastErr
	}
	if client == nil {
		return errors.New("通达信客户端未初始化")
	}
	return fn(client)
}

type flightCall struct {
	wg  sync.WaitGroup
	val interface{}
	err error
}

// inFlightGroup 零依赖请求合并器，避免同一瞬间相同参数重复穿透至通达信节点。
type inFlightGroup struct {
	mu    sync.Mutex
	calls map[string]*flightCall
}

func (g *inFlightGroup) Do(key string, fn func() (interface{}, error)) (interface{}, error) {
	g.mu.Lock()
	if g.calls == nil {
		g.calls = make(map[string]*flightCall)
	}
	if c, ok := g.calls[key]; ok {
		g.mu.Unlock()
		c.wg.Wait()
		return c.val, c.err
	}
	c := &flightCall{}
	c.wg.Add(1)
	g.calls[key] = c
	g.mu.Unlock()

	defer func() {
		g.mu.Lock()
		delete(g.calls, key)
		g.mu.Unlock()
		c.wg.Done()
	}()

	c.val, c.err = fn()
	return c.val, c.err
}

type shortCacheEntry struct {
	val       interface{}
	expiresAt time.Time
}

// shortTTLCache 轻量级短 TTL 内存缓存，限制容量上限并惰性淘汰过期条目。
type shortTTLCache struct {
	mu       sync.RWMutex
	maxItems int
	items    map[string]shortCacheEntry
}

func newShortTTLCache(maxItems int) *shortTTLCache {
	if maxItems <= 0 {
		maxItems = maxShortCacheItems
	}
	return &shortTTLCache{
		maxItems: maxItems,
		items:    make(map[string]shortCacheEntry, 64),
	}
}

func (c *shortTTLCache) Get(key string) (interface{}, bool) {
	now := time.Now()
	c.mu.RLock()
	ent, ok := c.items[key]
	c.mu.RUnlock()
	if !ok {
		return nil, false
	}
	if !ent.expiresAt.After(now) {
		c.mu.Lock()
		if cur, exists := c.items[key]; exists && !cur.expiresAt.After(time.Now()) {
			delete(c.items, key)
		}
		c.mu.Unlock()
		return nil, false
	}
	return ent.val, true
}

func (c *shortTTLCache) Set(key string, val interface{}, ttl time.Duration) {
	if ttl <= 0 {
		return
	}
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.items == nil {
		c.items = make(map[string]shortCacheEntry, 64)
	}
	if len(c.items) >= c.maxItems {
		for k, v := range c.items {
			if !v.expiresAt.After(now) {
				delete(c.items, k)
			}
		}
		if len(c.items) >= c.maxItems {
			// 超出上限时清理一半条目，避免无界增长
			removed := 0
			target := c.maxItems / 2
			for k := range c.items {
				delete(c.items, k)
				removed++
				if removed >= target {
					break
				}
			}
		}
	}
	c.items[key] = shortCacheEntry{
		val:       val,
		expiresAt: now.Add(ttl),
	}
}

var (
	runtimeFlight     inFlightGroup
	runtimeShortCache = newShortTTLCache(maxShortCacheItems)
)

func fetchQuotesCached(ctx context.Context, codes []string) (protocol.QuotesResp, error) {
	if len(codes) == 0 {
		return nil, errors.New("股票代码不能为空")
	}
	cacheKey := "quote:" + strings.Join(codes, ",")
	if v, ok := runtimeShortCache.Get(cacheKey); ok {
		return v.(protocol.QuotesResp), nil
	}

	val, err := runtimeFlight.Do(cacheKey, func() (interface{}, error) {
		if v, ok := runtimeShortCache.Get(cacheKey); ok {
			return v.(protocol.QuotesResp), nil
		}
		var quotes protocol.QuotesResp
		// 复制一份传入 GetQuote，防止 GetQuote 内部修改切片影响调用方及 cacheKey 语义。
		reqCodes := append([]string(nil), codes...)
		callErr := doWithTDXPool(ctx, func(c *tdx.Client) error {
			copied := append([]string(nil), reqCodes...)
			q, err := c.GetQuote(copied...)
			if err != nil {
				return err
			}
			quotes = q
			return nil
		})
		if callErr != nil {
			return nil, callErr
		}
		runtimeShortCache.Set(cacheKey, quotes, quoteCacheTTL)
		return quotes, nil
	})
	if err != nil {
		return nil, err
	}
	return val.(protocol.QuotesResp), nil
}

func cloneKlineResp(resp *protocol.KlineResp) *protocol.KlineResp {
	if resp == nil {
		return nil
	}
	cloned := make([]*protocol.Kline, len(resp.List))
	copy(cloned, resp.List)
	return &protocol.KlineResp{
		Count: resp.Count,
		List:  cloned,
	}
}

func fetchIndexCached(ctx context.Context, code, klineType string, limit uint16) (*protocol.KlineResp, error) {
	cacheKey := fmt.Sprintf("index:%s:%s:%d", strings.ToLower(strings.TrimSpace(code)), klineType, limit)
	if v, ok := runtimeShortCache.Get(cacheKey); ok {
		return cloneKlineResp(v.(*protocol.KlineResp)), nil
	}

	val, err := runtimeFlight.Do(cacheKey, func() (interface{}, error) {
		if v, ok := runtimeShortCache.Get(cacheKey); ok {
			return v.(*protocol.KlineResp), nil
		}
		var resp *protocol.KlineResp
		callErr := doWithTDXPool(ctx, func(c *tdx.Client) error {
			var r *protocol.KlineResp
			var err error
			switch klineType {
			case "minute1":
				r, err = c.GetIndex(protocol.TypeKlineMinute, code, 0, limit)
			case "minute5":
				r, err = c.GetIndex(protocol.TypeKline5Minute, code, 0, limit)
			case "minute15":
				r, err = c.GetIndex(protocol.TypeKline15Minute, code, 0, limit)
			case "minute30":
				r, err = c.GetIndex(protocol.TypeKline30Minute, code, 0, limit)
			case "hour":
				r, err = c.GetIndex(protocol.TypeKline60Minute, code, 0, limit)
			case "week":
				r, err = c.GetIndexWeekAll(code)
				if r != nil && len(r.List) > int(limit) {
					r.List = r.List[:limit]
					r.Count = limit
				}
			case "month":
				r, err = c.GetIndexMonthAll(code)
				if r != nil && len(r.List) > int(limit) {
					r.List = r.List[:limit]
					r.Count = limit
				}
			case "day":
				fallthrough
			default:
				r, err = c.GetIndexDay(code, 0, limit)
			}
			if err != nil {
				return err
			}
			resp = r
			return nil
		})
		if callErr != nil {
			return nil, callErr
		}
		runtimeShortCache.Set(cacheKey, resp, indexCacheTTL)
		return resp, nil
	})
	if err != nil {
		return nil, err
	}
	return cloneKlineResp(val.(*protocol.KlineResp)), nil
}

func fetchKlineHistoryCached(ctx context.Context, code, klineType string, limit uint16) (*protocol.KlineResp, error) {
	cacheKey := fmt.Sprintf("kline:%s:%s:%d", strings.ToLower(strings.TrimSpace(code)), klineType, limit)
	if v, ok := runtimeShortCache.Get(cacheKey); ok {
		return cloneKlineResp(v.(*protocol.KlineResp)), nil
	}

	val, err := runtimeFlight.Do(cacheKey, func() (interface{}, error) {
		if v, ok := runtimeShortCache.Get(cacheKey); ok {
			return v.(*protocol.KlineResp), nil
		}
		var resp *protocol.KlineResp
		callErr := doWithTDXPool(ctx, func(c *tdx.Client) error {
			var r *protocol.KlineResp
			var err error
			switch klineType {
			case "minute1":
				r, err = c.GetKlineMinute(code, 0, limit)
			case "minute5":
				r, err = c.GetKline5Minute(code, 0, limit)
			case "minute15":
				r, err = c.GetKline15Minute(code, 0, limit)
			case "minute30":
				r, err = c.GetKline30Minute(code, 0, limit)
			case "hour":
				r, err = c.GetKlineHour(code, 0, limit)
			default:
				return fmt.Errorf("不支持的分钟周期: %s", klineType)
			}
			if err != nil {
				return err
			}
			resp = r
			return nil
		})
		if callErr != nil {
			return nil, callErr
		}
		runtimeShortCache.Set(cacheKey, resp, klineCacheTTL)
		return resp, nil
	})
	if err != nil {
		return nil, err
	}
	return cloneKlineResp(val.(*protocol.KlineResp)), nil
}
