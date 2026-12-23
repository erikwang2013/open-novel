package middleware

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/erikwang2013/security-go/httpval"
	"github.com/erikwang2013/security-go/storage"
	"github.com/redis/go-redis/v9"

	"open-novel/backend/internal/pkg"
)

func memBlacklist() *httpval.IPBlacklist {
	return httpval.NewIPBlacklist(storage.NewMemory())
}

func TestCheckAttackBlockHigh(t *testing.T) {
	r := httptestReq("http://x/api/search?q=../../etc/passwd", "10.0.0.1")
	if err := checkAttack(r, memBlacklist()); err != pkg.ErrPermission {
		t.Fatalf("want ErrPermission, got %v", err)
	}
}

func TestCheckAttackAllowBenign(t *testing.T) {
	r := httptestReq("http://x/api/search?q=hello", "10.0.0.2")
	if err := checkAttack(r, memBlacklist()); err != nil {
		t.Fatalf("benign request should pass, got %v", err)
	}
}

// 合法 Bearer JWT 是预期凭证：不能触发 data_leak/High，更不能累计封禁 IP。
func TestCheckAttackAllowsBearerJWT(t *testing.T) {
	bl := memBlacklist()
	ip := fmt.Sprintf("10.2.%d.%d", time.Now().UnixNano()%250, time.Now().UnixNano()%250)
	token := "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U"
	for i := 0; i < 10; i++ { // 超过 5 次封禁阈值仍须放行
		r := httptestReq("http://x/api/users/me", ip)
		r.Header.Set("Authorization", "Bearer "+token)
		if err := checkAttack(r, bl); err != nil {
			t.Fatalf("bearer jwt %d should pass, got %v", i, err)
		}
	}
	// 同一 IP 的真实注入仍会被拦，确认只排除了 Authorization。
	attack := httptestReq("http://x/api/search?q=../../etc/passwd", ip)
	if err := checkAttack(attack, bl); err != pkg.ErrPermission {
		t.Fatalf("real attack after bearer jwt should be blocked, got %v", err)
	}
}

// 5 次高危攻击后 IP 被拉黑，后续普通请求也被拒绝。
func TestCheckAttackBansIP(t *testing.T) {
	bl := memBlacklist()
	ip := fmt.Sprintf("10.1.%d.%d", time.Now().UnixNano()%250, time.Now().UnixNano()%250)
	attack := httptestReq("http://x/api/search?q=../../etc/passwd", ip)
	for i := 0; i < 5; i++ {
		if err := checkAttack(attack, bl); err != pkg.ErrPermission {
			t.Fatalf("attack %d should be blocked, got %v", i, err)
		}
	}
	benign := httptestReq("http://x/api/search?q=hello", ip)
	if err := checkAttack(benign, bl); err != pkg.ErrPermission {
		t.Fatalf("banned IP should be blocked on benign request, got %v", err)
	}
}

// TestRedisBackendSharedBan: Redis 后端跨实例共享封禁：实例 A 触发封禁后，实例 B 的 Detect 也拒绝。
// 需本地 Redis(6380)；不可用时跳过。
func TestRedisBackendSharedBan(t *testing.T) {
	rdb1 := redis.NewClient(&redis.Options{Addr: "127.0.0.1:6380"})
	if err := rdb1.Ping(context.Background()).Err(); err != nil {
		t.Skipf("redis 不可用，跳过: %v", err)
	}
	rdb2 := redis.NewClient(&redis.Options{Addr: "127.0.0.1:6380"})
	bl1 := httpval.NewIPBlacklist(&redisBackend{rdb: rdb1})
	bl2 := httpval.NewIPBlacklist(&redisBackend{rdb: rdb2})
	ip := fmt.Sprintf("10.8.%d.%d", time.Now().UnixNano()%250, time.Now().UnixNano()%250)
	t.Cleanup(func() {
		rdb1.Del(context.Background(), "sec:hits:"+ip, "sec:ban:"+ip)
	})
	for i := 0; i < 5; i++ {
		if _, err := bl1.RecordAttack(ip); err != nil {
			t.Fatalf("RecordAttack %d: %v", i, err)
		}
	}
	if res := bl2.Detect(ip); !res.Detected {
		t.Fatal("实例 A 封禁后，实例 B 应同样检测为封禁")
	}
}

func httptestReq(url, ip string) *http.Request {
	r, _ := http.NewRequest("GET", url, nil)
	r.Header.Set("X-Forwarded-For", ip)
	return r
}
