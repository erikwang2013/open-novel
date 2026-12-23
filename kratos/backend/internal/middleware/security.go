package middleware

// 攻击检测中间件：security-go 对 URL/Query/Headers/Cookies 做注入扫描。
// High/Critical 直接拒绝并计入 IP 黑名单（5 次/60s → 封禁 15min，httpval 默认值，与安全图一致）；
// Low/Medium 仅记日志放行（避免低档误杀）。只扫请求头不读 body，不污染后续 handler 的 body 读取。
// IP 黑名单走 Redis 后端，多实例共享封禁与攻击计数。

import (
	"context"
	"net/http"
	"time"

	"github.com/erikwang2013/security-go"
	"github.com/erikwang2013/security-go/all"
	"github.com/erikwang2013/security-go/httpval"
	"github.com/go-kratos/kratos/v2/log"
	"github.com/go-kratos/kratos/v2/middleware"
	"github.com/go-kratos/kratos/v2/transport"
	khttp "github.com/go-kratos/kratos/v2/transport/http"
	"github.com/redis/go-redis/v9"

	"open-novel/backend/internal/pkg"
)

var securityEngine = func() *security.Engine {
	e := security.NewEngine()
	all.RegisterAll(e)
	return e
}()

// redisBackend 实现 security-go storage.Backend：Redis 共享 IP 攻击计数与封禁。
type redisBackend struct{ rdb *redis.Client }

func (b *redisBackend) Incr(key string, window time.Duration) (int, error) {
	ctx := context.Background()
	k := "sec:hits:" + key
	pipe := b.rdb.Pipeline()
	incr := pipe.Incr(ctx, k)
	pipe.Expire(ctx, k, window)
	if _, err := pipe.Exec(ctx); err != nil {
		return 0, err
	}
	return int(incr.Val()), nil
}

func (b *redisBackend) Get(key string) (int, error) {
	n, err := b.rdb.Get(context.Background(), "sec:hits:"+key).Int()
	if err == redis.Nil {
		return 0, nil
	}
	return n, err
}

func (b *redisBackend) Block(key string, duration time.Duration) error {
	return b.rdb.Set(context.Background(), "sec:ban:"+key, "1", duration).Err()
}

func (b *redisBackend) IsBlocked(key string) (bool, error) {
	n, err := b.rdb.Exists(context.Background(), "sec:ban:"+key).Result()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

func (b *redisBackend) Close() error { return nil }

// Security 攻击检测中间件；IP 黑名单取 ClientIP（XFF 末跳，与 RateLimit 同源），Redis 共享。
func Security(rdb *redis.Client) middleware.Middleware {
	ipBlacklist := httpval.NewIPBlacklist(&redisBackend{rdb: rdb})
	return func(next middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			tr, ok := transport.FromServerContext(ctx)
			if !ok {
				return next(ctx, req)
			}
			ht, isHTTP := tr.(*khttp.Transport)
			if !isHTTP {
				return next(ctx, req) // gRPC 不走 HTTP 攻击面，跳过
			}
			if err := checkAttack(ht.Request(), ipBlacklist); err != nil {
				return nil, err
			}
			return next(ctx, req)
		}
	}
}

// checkAttack 返回 nil 放行；高危/已封禁返回 403。高危命中按攻击源计数。
func checkAttack(r *http.Request, ipBlacklist *httpval.IPBlacklist) error {
	ip := pkg.ClientIP(r.Header.Get("X-Forwarded-For"), r.RemoteAddr)
	if res := ipBlacklist.Detect(ip); res.Detected {
		log.Warnf("security: %s", res.Message)
		return pkg.ErrPermission
	}
	// Authorization: Bearer <JWT> 是预期凭证，security-go 的 data_leak 正则会把它判为 High；
	// 只对扫描副本去掉该头，JWT 合法性交给 AuthManager，URL/query/其它头/Cookie 照常扫描。
	scan := r.Clone(r.Context())
	scan.Header.Del("Authorization")
	for _, res := range securityEngine.DetectRequest(scan) {
		if !res.Detected {
			continue
		}
		if res.Severity >= security.SeverityHigh {
			// 空 IP 不计数，避免无 XFF 的请求共享同一 key 被集体封禁。
			if ip != "" {
				if banned, err := ipBlacklist.RecordAttack(ip); err == nil && banned {
					log.Warnf("security: IP %s banned after attacks", ip)
				}
			}
			log.Warnf("security: blocked %s (%s)", res.Name, res.Message)
			return pkg.ErrPermission
		}
		log.Infof("security: %s (%s)", res.Name, res.Message)
	}
	return nil
}
