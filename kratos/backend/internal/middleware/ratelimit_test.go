package middleware

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// TestAllowSharedAcrossInstances: 固定窗口计数在 Redis 共享，两张客户端（模拟两实例）
// 共用同一配额。需本地 Redis(6380)；不可用时跳过。
func TestAllowSharedAcrossInstances(t *testing.T) {
	rdb1 := redis.NewClient(&redis.Options{Addr: "127.0.0.1:6380"})
	if err := rdb1.Ping(context.Background()).Err(); err != nil {
		t.Skipf("redis 不可用，跳过: %v", err)
	}
	rdb2 := redis.NewClient(&redis.Options{Addr: "127.0.0.1:6380"})
	ctx := context.Background()
	ip := "10.9.9.9"
	for attempt := 0; attempt < 2; attempt++ {
		path := fmt.Sprintf("/api/test:%d:%d", time.Now().UnixNano(), attempt)
		bucket := time.Now().Unix() / 60
		ok1 := allow(ctx, rdb1, path, ip, 2)
		ok2 := allow(ctx, rdb2, path, ip, 2)
		blocked := allow(ctx, rdb1, path, ip, 2)
		if time.Now().Unix()/60 != bucket {
			continue // 跨分钟桶，计数已重置，换 key 重试
		}
		if !ok1 || !ok2 || blocked {
			t.Fatalf("limit 2 across two clients: want allow,allow,block got %v,%v,%v", ok1, ok2, blocked)
		}
		return
	}
	t.Skip("跨分钟桶，跳过")
}
