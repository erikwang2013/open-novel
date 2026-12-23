package server

// HTTP/gRPC 服务组装：middleware 链（§六 recovery/ratelimit/jwt/validate/tracing）
// + 业务码错误编码（≥100000 → HTTP 200 + {code,reason,message}，§四）。

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"

	"github.com/go-kratos/kratos/v2/log"

	kerrors "github.com/go-kratos/kratos/v2/errors"
	"github.com/go-kratos/kratos/v2/middleware/logging"
	"github.com/go-kratos/kratos/v2/middleware/recovery"
	"github.com/go-kratos/kratos/v2/transport/grpc"
	khttp "github.com/go-kratos/kratos/v2/transport/http"
	"github.com/redis/go-redis/v9"

	adminv1 "open-novel/backend/api/admin/v1"
	bookv1 "open-novel/backend/api/book/v1"
	chapterv1 "open-novel/backend/api/chapter/v1"
	commentv1 "open-novel/backend/api/comment/v1"
	paymentv1 "open-novel/backend/api/payment/v1"
	recommendationv1 "open-novel/backend/api/recommendation/v1"
	searchv1 "open-novel/backend/api/search/v1"
	userv1 "open-novel/backend/api/user/v1"
	"open-novel/backend/internal/conf"
	"open-novel/backend/internal/middleware"
	"open-novel/backend/internal/pkg"
	"open-novel/backend/internal/service"
)

// 限流路由表（按路径模板，§六）：登录/评论发布/举报/搜索/支付回调。
var rateLimits = map[string]int{
	"/api/users/login":                 10,
	"/api/comments":                    10,
	"/api/comments/{id}/report":        5,
	"/api/search":                      10,
	"/api/payments/webhook/{provider}": 30,
}

func NewHTTPServer(c *conf.Server, am *pkg.AuthManager, rdb *redis.Client, logger log.Logger,
	user *service.UserService, book *service.BookService, chapter *service.ChapterService,
	comment *service.CommentService, search *service.SearchService, rec *service.RecommendationService,
	pay *service.PaymentService, admin *service.AdminService,
) *khttp.Server {
	opts := []khttp.ServerOption{
		khttp.Filter(corsFilter()),
		khttp.Middleware(
			recovery.Recovery(),
			logging.Server(logger),
			middleware.ApiVersion(),
			middleware.RateLimit(rateLimits, rdb),
			middleware.Security(rdb),
			middleware.RawBody(),
			middleware.OptionalAuth(am),
		),
		khttp.ResponseEncoder(respEncoder),
		khttp.ErrorEncoder(errEncoder),
	}
	if c.HttpAddr != "" {
		opts = append(opts, khttp.Address(c.HttpAddr))
	}
	srv := khttp.NewServer(opts...)
	userv1.RegisterUserHTTPServer(srv, user)
	bookv1.RegisterBookHTTPServer(srv, book)
	chapterv1.RegisterChapterHTTPServer(srv, chapter)
	commentv1.RegisterCommentHTTPServer(srv, comment)
	searchv1.RegisterSearchHTTPServer(srv, search)
	recommendationv1.RegisterRecommendationHTTPServer(srv, rec)
	paymentv1.RegisterPaymentHTTPServer(srv, pay)
	adminv1.RegisterAdminHTTPServer(srv, admin)

	return srv
}

func NewGRPCServer(c *conf.Server, am *pkg.AuthManager, logger log.Logger,
	user *service.UserService, book *service.BookService, chapter *service.ChapterService,
	comment *service.CommentService, search *service.SearchService, rec *service.RecommendationService,
	pay *service.PaymentService, admin *service.AdminService,
) *grpc.Server {
	opts := []grpc.ServerOption{
		grpc.Middleware(
			recovery.Recovery(),
			logging.Server(logger),
			middleware.OptionalAuth(am),
		),
	}
	if c.GrpcAddr != "" {
		opts = append(opts, grpc.Address(c.GrpcAddr))
	}
	srv := grpc.NewServer(opts...)
	userv1.RegisterUserServer(srv, user)
	bookv1.RegisterBookServer(srv, book)
	chapterv1.RegisterChapterServer(srv, chapter)
	commentv1.RegisterCommentServer(srv, comment)
	searchv1.RegisterSearchServer(srv, search)
	recommendationv1.RegisterRecommendationServer(srv, rec)
	paymentv1.RegisterPaymentServer(srv, pay)
	adminv1.RegisterAdminServer(srv, admin)
	return srv
}

// corsFilter CORS：来源读 CORS_ORIGINS（逗号分隔，默认 *）；具体来源回显 + Vary。
// Bearer token 鉴权不需要 cookie，故不设 Allow-Credentials。
func corsFilter() khttp.FilterFunc {
	var origins []string
	for _, o := range strings.Split(os.Getenv("CORS_ORIGINS"), ",") {
		if o = strings.TrimSpace(o); o != "" && o != "*" {
			origins = append(origins, o)
		}
	}
	allowAll := len(origins) == 0
	allowed := make(map[string]struct{}, len(origins))
	for _, o := range origins {
		allowed[o] = struct{}{}
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			h := w.Header()
			h.Set("Access-Control-Allow-Methods", "GET,POST,PUT,PATCH,DELETE,OPTIONS")
			h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, X-Api-Version")
			h.Set("Access-Control-Max-Age", "600")
			origin := r.Header.Get("Origin")
			if allowAll {
				h.Set("Access-Control-Allow-Origin", "*")
			} else if _, ok := allowed[origin]; ok && origin != "" {
				h.Set("Access-Control-Allow-Origin", origin)
				h.Add("Vary", "Origin")
			}
			if r.Method == http.MethodOptions { // 预检不进路由
				w.WriteHeader(http.StatusNoContent)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// respEncoder 渠道回调应答：第三方要求 HTTP 200 纯文本 success；其余走默认 JSON。
// 错误仍由 ErrorEncoder 输出，不会变成 success。
func respEncoder(w http.ResponseWriter, r *http.Request, v any) error {
	if strings.HasPrefix(r.URL.Path, "/api/payments/webhook/") {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, err := w.Write([]byte("success"))
		return err
	}
	return khttp.DefaultResponseEncoder(w, r, v)
}

// errEncoder webhook 失败必须非 2xx（渠道据此重试，避免付款未开通）；
// 其余业务码（≥100000）→ HTTP 200 + 业务码；标准码（100-599）→ 原样状态。
func errEncoder(w http.ResponseWriter, r *http.Request, err error) {
	se := kerrors.FromError(err)
	status := http.StatusInternalServerError
	if !strings.HasPrefix(r.URL.Path, "/api/payments/webhook/") {
		switch {
		case se.Code >= 100000:
			status = http.StatusOK // §四：HTTP 状态与业务码分离
		case se.Code >= 100 && se.Code < 600:
			status = int(se.Code)
		}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"code": se.Code, "reason": se.Reason, "message": se.Message, "detail": nil,
	})
}
