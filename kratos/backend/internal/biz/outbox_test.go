package biz

// Outbox 任务队列与超时订单清理测试。需本地 MySQL(3307)/Redis(6380)/OpenSearch(9200)。

import (
	"context"
	"testing"
	"time"

	"open-novel/backend/internal/conf"
	"open-novel/backend/internal/data"
)

func newOutboxTestData(t *testing.T) *data.Data {
	t.Helper()
	d, err := data.NewData(&conf.Data{
		DbDsn:          "root:novel_dev_2026@tcp(127.0.0.1:3307)/novel?charset=utf8mb4&parseTime=True&loc=Local",
		RedisAddr:      "127.0.0.1:6380",
		OpensearchAddr: "http://127.0.0.1:9200",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Cache.Close() })
	return d
}

// TestOutboxImmediateAndRetry: 立即执行成功删行、失败保留并退避；worker 重放到点任务。
func TestOutboxImmediateAndRetry(t *testing.T) {
	d := newOutboxTestData(t)
	ctx := context.Background()
	search := NewSearchUsecase(d)

	// 立即执行：cache_del 成功 → 缓存被删 + 任务行删除
	key := "outbox:test:" + time.Now().Format("150405.000000")
	d.Cache.Set(ctx, key, "v", time.Minute)
	taskID, err := enqueueTask(d.DB, outboxCacheDel, key)
	if err != nil {
		t.Fatal(err)
	}
	runOutboxNow(ctx, d.DB, d.Cache, search, taskID)
	if _, ok := d.Cache.Get(ctx, key); ok {
		t.Fatal("cache_del 任务应删除缓存")
	}
	var cnt int64
	d.DB.Model(&data.Outbox{}).Where("id = ?", taskID).Count(&cnt)
	if cnt != 0 {
		t.Fatal("成功任务应删除行")
	}

	// 失败退避：指向不存在书籍的 search_sync → 记一次失败并延后重试
	badID, err := enqueueTask(d.DB, outboxSearchSync, "999999999999")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.DB.Delete(&data.Outbox{}, badID) })
	processOutbox(ctx, d, search)
	var got data.Outbox
	if err := d.DB.First(&got, badID).Error; err != nil {
		t.Fatalf("失败任务应保留: %v", err)
	}
	if got.Attempts != 1 || !got.NextTryAt.After(time.Now()) {
		t.Fatalf("失败任务应 attempts=1 且 next_try_at 延后: %+v", got)
	}

	// worker 重放成功路径：到点的 cache_del_pattern 执行并删行
	d.Cache.Set(ctx, key, "v2", time.Minute)
	okID, err := enqueueTask(d.DB, outboxCacheDelPattern, "outbox:test:*")
	if err != nil {
		t.Fatal(err)
	}
	d.DB.Model(&data.Outbox{}).Where("id = ?", okID).Update("next_try_at", time.Now().Add(-time.Second))
	processOutbox(ctx, d, search)
	if _, ok := d.Cache.Get(ctx, key); ok {
		t.Fatal("worker 应执行 cache_del_pattern")
	}
	d.DB.Model(&data.Outbox{}).Where("id = ?", okID).Count(&cnt)
	if cnt != 0 {
		t.Fatal("worker 成功后应删行")
	}
}

// TestCloseExpiredOrders: 超过 pendingCloseAfter 的待支付订单被置为已关闭，未超时订单不受影响。
func TestCloseExpiredOrders(t *testing.T) {
	d := newOutboxTestData(t)
	ctx := context.Background()
	old := data.PaymentOrder{OrderNo: "outbox-old-" + time.Now().Format("150405.000000"),
		UserID: 1, Amount: 1, Currency: "USD", Status: 0, CreatedAt: time.Now().Add(-time.Hour)}
	fresh := data.PaymentOrder{OrderNo: "outbox-fresh-" + time.Now().Format("150405.000000"),
		UserID: 1, Amount: 1, Currency: "USD", Status: 0, CreatedAt: time.Now()}
	for _, o := range []*data.PaymentOrder{&old, &fresh} {
		if err := d.DB.Create(o).Error; err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		d.DB.Delete(&data.PaymentOrder{}, old.ID)
		d.DB.Delete(&data.PaymentOrder{}, fresh.ID)
	})

	closeExpiredOrders(ctx, d.DB)

	var gotOld, gotFresh data.PaymentOrder
	if err := d.DB.First(&gotOld, old.ID).Error; err != nil {
		t.Fatal(err)
	}
	if gotOld.Status != 3 {
		t.Fatalf("超时订单应置为已关闭(3)，got %d", gotOld.Status)
	}
	if err := d.DB.First(&gotFresh, fresh.ID).Error; err != nil {
		t.Fatal(err)
	}
	if gotFresh.Status != 0 {
		t.Fatalf("未超时订单应保持待支付(0)，got %d", gotFresh.Status)
	}
}
