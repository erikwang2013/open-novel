package biz

// Outbox 事务性副作用任务：搜索索引同步 / CDN 失效 / 缓存失效。
// 与业务写入同事务登记，提交后立即尝试一次；失败或进程在提交后中断，由后台 worker
// 重试直至成功（最多 outboxMaxAttempts 次）。多实例可能重复执行同一任务——各副作用均幂等。

import (
	"context"
	"encoding/json"
	"log"
	"strconv"
	"time"

	"gorm.io/gorm"
	gormdb "gorm.io/plugin/dbresolver"

	"open-novel/backend/internal/data"
)

const (
	outboxSearchSync      = "search_sync"
	outboxCdnPurge        = "cdn_purge"
	outboxCacheDel        = "cache_del"
	outboxCacheDelPattern = "cache_del_pattern"

	outboxPollInterval = 5 * time.Second
	outboxBatchSize    = 20
	outboxMaxAttempts  = 10
)

type cdnPurgePayload struct {
	ID    uint64   `json:"id"`
	Langs []string `json:"langs"`
}

// enqueueTask 在业务事务 tx 内登记任务，返回任务 id 供提交后立即执行（runOutboxNow）。
// NextTryAt 截断到秒：MySQL DATETIME 会把小数秒四舍五入，否则刚登记的任务可能晚 1s 才被选中。
func enqueueTask(tx *gorm.DB, kind, payload string) (uint64, error) {
	t := data.Outbox{Kind: kind, Payload: payload, NextTryAt: time.Now().Truncate(time.Second)}
	if err := tx.Create(&t).Error; err != nil {
		return 0, err
	}
	return t.ID, nil
}

// enqueueCdnPurge 登记章节 CDN 失效任务；无 CDN 配置时执行是空操作并直接删除任务。
func enqueueCdnPurge(tx *gorm.DB, chapterID uint64, langs []string) (uint64, error) {
	b, _ := json.Marshal(cdnPurgePayload{ID: chapterID, Langs: langs})
	return enqueueTask(tx, outboxCdnPurge, string(b))
}

// runOutboxNow 提交后立即执行任务：成功删行，失败留给 worker 重试（不阻断主流程）。
func runOutboxNow(ctx context.Context, db *gorm.DB, cache *data.Cache, search *SearchUsecase, ids ...uint64) {
	if len(ids) == 0 {
		return
	}
	var tasks []data.Outbox
	if err := db.Clauses(gormdb.Write).WithContext(ctx).Where("id IN ?", ids).Find(&tasks).Error; err != nil {
		log.Printf("outbox: load tasks failed: %v", err)
		return
	}
	for i := range tasks {
		t := &tasks[i]
		if err := runOutboxTask(ctx, db, cache, search, t); err != nil {
			log.Printf("outbox: %s %s failed (worker will retry): %v", t.Kind, t.Payload, err)
			continue
		}
		db.WithContext(ctx).Delete(&data.Outbox{}, t.ID)
	}
}

// runOutboxTask 执行单个任务；坏 payload/未知类型返回 nil（直接丢弃）。
func runOutboxTask(ctx context.Context, db *gorm.DB, cache *data.Cache, search *SearchUsecase, t *data.Outbox) error {
	switch t.Kind {
	case outboxSearchSync:
		id, err := strconv.ParseUint(t.Payload, 10, 64)
		if err != nil {
			return nil
		}
		return syncBookIndex(ctx, db, search, id)
	case outboxCdnPurge:
		var p cdnPurgePayload
		if err := json.Unmarshal([]byte(t.Payload), &p); err != nil {
			return nil
		}
		pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		return purgeChapters(pctx, p.ID, p.Langs)
	case outboxCacheDel:
		if cache != nil {
			cache.Del(ctx, t.Payload)
		}
		return nil
	case outboxCacheDelPattern:
		if cache != nil {
			cache.DelPattern(ctx, t.Payload)
		}
		return nil
	}
	return nil
}

// RunOutboxWorker 后台重试未完成的任务，并主动关闭超时未支付订单（此前只在 GetOrder 惰性关闭）。
// 阻塞运行，由 main 以 goroutine 启动；ctx 取消时退出。
func RunOutboxWorker(ctx context.Context, d *data.Data, search *SearchUsecase) {
	ticker := time.NewTicker(outboxPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			processOutbox(ctx, d, search)
			closeExpiredOrders(ctx, d.DB)
		}
	}
}

func processOutbox(ctx context.Context, d *data.Data, search *SearchUsecase) {
	var tasks []data.Outbox
	if err := d.DB.Clauses(gormdb.Write).WithContext(ctx).
		Where("next_try_at <= ?", time.Now()).Order("id").Limit(outboxBatchSize).Find(&tasks).Error; err != nil {
		return
	}
	for i := range tasks {
		t := &tasks[i]
		err := runOutboxTask(ctx, d.DB, d.Cache, search, t)
		if err == nil {
			d.DB.WithContext(ctx).Delete(&data.Outbox{}, t.ID)
			continue
		}
		attempts := t.Attempts + 1
		if attempts >= outboxMaxAttempts {
			log.Printf("outbox: drop %s %s after %d attempts: %v", t.Kind, t.Payload, attempts, err)
			d.DB.WithContext(ctx).Delete(&data.Outbox{}, t.ID)
			continue
		}
		backoff := time.Duration(min(1<<attempts, 300)) * time.Second
		d.DB.Clauses(gormdb.Write).WithContext(ctx).Model(&data.Outbox{}).Where("id = ?", t.ID).
			Updates(map[string]any{"attempts": attempts, "next_try_at": time.Now().Add(backoff)})
	}
}

// closeExpiredOrders 未支付超过 pendingCloseAfter 的订单置为已关闭（3）。
// 真实付款回调仍可重新打开并结算（settle 接受 status IN (0,3)）。
func closeExpiredOrders(ctx context.Context, db *gorm.DB) {
	db.Clauses(gormdb.Write).WithContext(ctx).Model(&data.PaymentOrder{}).
		Where("status = 0 AND created_at < ?", time.Now().Add(-pendingCloseAfter)).
		Update("status", 3)
}
