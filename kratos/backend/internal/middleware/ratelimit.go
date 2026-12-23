package middleware

// 按路径限流中间件（§六）：Redis 固定窗口计数（按分钟分桶），跨实例共享配额。
// 路由表来自 svc1：login 10/分钟，comment 发布 10/分钟、举报 5/分钟，search 10/分钟，
// 支付回调 30/分钟。注意：路径不含版本（/api/...），版本经 X-Api-Version 头协商。

import (
	"context"
	"fmt"
	"time"

	"github.com/go-kratos/kratos/v2/middleware"
	"github.com/go-kratos/kratos/v2/transport"
	khttp "github.com/go-kratos/kratos/v2/transport/http"
	"github.com/redis/go-redis/v9"

	"open-novel/backend/internal/pkg"
)

// RateLimit 按路径限流；limits 形如 {"/api/users/login": 10}，未列出的路径放行。
// Redis 不可用时放行（fail-open），避免缓存故障放大成全站 429。
func RateLimit(limits map[string]int, rdb *redis.Client) middleware.Middleware {
	return func(next middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			tr, ok := transport.FromServerContext(ctx)
			if !ok {
				return next(ctx, req)
			}
			// HTTP 用路由模板（"/api/users/login"）匹配；gRPC 用 operation，未列出的放行。
			key := tr.Operation()
			ip := pkg.ClientIP(tr.RequestHeader().Get("X-Forwarded-For"), "")
			if ht, isHTTP := tr.(*khttp.Transport); isHTTP {
				key = ht.PathTemplate()
				ip = pkg.ClientIP(ht.RequestHeader().Get("X-Forwarded-For"), ht.Request().RemoteAddr)
			}
			if limit, hit := limits[key]; hit && !allow(ctx, rdb, key, ip, limit) {
				return nil, pkg.ErrTooMany
			}
			return next(ctx, req)
		}
	}
}

// allow 固定窗口计数：key = rl:<path>:<ip>:<分钟桶>，TTL 2min 覆盖桶边界。
func allow(ctx context.Context, rdb *redis.Client, path, ip string, limit int) bool {
	key := fmt.Sprintf("rl:%s:%s:%d", path, ip, time.Now().Unix()/60)
	pipe := rdb.Pipeline()
	incr := pipe.Incr(ctx, key)
	pipe.Expire(ctx, key, 2*time.Minute)
	if _, err := pipe.Exec(ctx); err != nil {
		return true
	}
	return int(incr.Val()) <= limit
}
