package cdn

// CDN 失效编排（设计 §三）：Provider 接口 + Manager 并发广播 + 批量/限速/每日限额工具。
// 纯 HTTP 标准库，不依赖 DB/conf，可独立测试。

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sync"
	"time"
)

// Provider 厂商适配器：一次调用清理一批缓存对象。
type Provider interface {
	Name() string
	Purge(ctx context.Context, keys []string) error // keys 为全量对象 key（如 chapter/123?lang=zh-CN）
}

// Manager 编排：由启用厂商列表构造，Purge 时并发广播全部。
type Manager struct{ providers []Provider }

// NewManager 空列表 → 空 manager（全禁用，行为等同现状未启用）。
func NewManager(providers []Provider) *Manager { return &Manager{providers: providers} }

// Providers 当前厂商列表（测试/诊断用）。
func (m *Manager) Providers() []Provider { return m.providers }

// Purge 并发广播，返回任一厂商的失败（供 outbox 重试；调用方可忽略）。
func (m *Manager) Purge(ctx context.Context, keys []string) error {
	if len(m.providers) == 0 || len(keys) == 0 {
		return nil
	}
	keys = dedupe(keys)
	var wg sync.WaitGroup
	errs := make(chan error, len(m.providers))
	for _, p := range m.providers {
		wg.Add(1)
		go func(p Provider) {
			defer wg.Done()
			if err := m.purgeOne(ctx, p, keys); err != nil {
				errs <- err
			}
		}(p)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		return err
	}
	return nil
}

// purgeOne 单厂商发送：429/5xx 重试一次（1s 退避），仍失败记 warn 并返回错误。
// ponytail: 固定 1s 退避 + 单次重试；重试不感知 ctx 且整批重跑，更长期的重试由上层 outbox 负责。
func (m *Manager) purgeOne(ctx context.Context, p Provider, keys []string) error {
	for attempt := 0; attempt < 2; attempt++ {
		err := p.Purge(ctx, keys)
		if err == nil {
			return nil
		}
		if attempt == 0 && httpRetriable(err) {
			time.Sleep(time.Second)
			continue
		}
		log.Printf("[cdn] %s purge failed: %v", p.Name(), err)
		return err
	}
	return nil
}

// retriableError 可重试的 HTTP 错误（429/5xx）。
type retriableError struct{ status int }

func (e *retriableError) Error() string { return fmt.Sprintf("http %d", e.status) }

func httpRetriable(err error) bool {
	var re *retriableError
	return errors.As(err, &re) && (re.status == http.StatusTooManyRequests || re.status >= 500)
}

// dedupe 去重保序。
func dedupe(keys []string) []string {
	seen := make(map[string]struct{}, len(keys))
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, k)
	}
	return out
}

// httpClient 厂商 API 共用客户端：5s 超时（沿用现状）。
var httpClient = &http.Client{Timeout: 5 * time.Second}

// cfgString 配置读取（JSON 序列化后均为字符串）。
func cfgString(cfg map[string]any, key string) string {
	s, _ := cfg[key].(string)
	return s
}

// non2xx 统一判定：429/5xx → retriableError（manager 重试一次）；其余 → 普通错误（仅记日志）。
func non2xx(status int) error {
	if status == http.StatusTooManyRequests || status >= 500 {
		return &retriableError{status: status}
	}
	return fmt.Errorf("http %d", status)
}
