package data

import (
	"context"
	"fmt"
	"log"
	"os"
	"reflect"
	"strconv"

	"github.com/bwmarrin/snowflake"
	"github.com/redis/go-redis/v9"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/plugin/dbresolver"

	"open-novel/backend/internal/conf"
)

// Data 聚合所有持久化依赖，biz 用例层直接持有（单实现，跳过 repo 接口）。
type Data struct {
	DB    *gorm.DB
	RDB   *redis.Client
	Cache *Cache
	ES    *ES
}

// sfNodeIDFromEnv 读 SNOWFLAKE_NODE_ID（0..1023），未设置默认 1（兼容单实例）。
// 负载均衡多实例部署必须给每实例分配不同 node id，否则同毫秒可能生成重复主键。
func sfNodeIDFromEnv() int64 {
	s := os.Getenv("SNOWFLAKE_NODE_ID")
	if s == "" {
		return 1
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil || v < 0 || v > 1023 {
		panic("invalid SNOWFLAKE_NODE_ID " + strconv.Quote(s) + " (want 0..1023)")
	}
	return v
}

var sfNode = func() *snowflake.Node {
	n, err := snowflake.NewNode(sfNodeIDFromEnv())
	if err != nil {
		panic(err)
	}
	return n
}()

// assignSnowflakeID 在 INSERT 前为主键为 0 的记录分配 snowflake id，并关闭
// AutoIncrement 回写：列已无自增，LastInsertId 恒 0，避免 INSERT 后 gorm 把结构体
// 主键覆盖为 0（book.go/translate.go 有 Create 后立即用 b.ID/ch.ID 的调用点）。
func assignSnowflakeID(db *gorm.DB) {
	stmt := db.Statement
	f := stmt.Schema.PrioritizedPrimaryField
	if f == nil {
		return
	}
	f.AutoIncrement = false
	set := func(v reflect.Value) { // v: struct（可寻址）
		elem := reflect.Indirect(v)
		pk := elem.FieldByIndex(f.StructField.Index)
		if !pk.CanSet() {
			return // 非指针 Create 的不可寻址值：跳过，防 reflect panic
		}
		switch pk.Kind() {
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
			if pk.Uint() == 0 {
				pk.SetUint(uint64(sfNode.Generate().Int64()))
			}
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			if pk.Int() == 0 {
				pk.SetInt(sfNode.Generate().Int64())
			}
		}
	}
	switch stmt.ReflectValue.Kind() {
	case reflect.Struct:
		set(stmt.ReflectValue)
	case reflect.Slice:
		for i := 0; i < stmt.ReflectValue.Len(); i++ {
			set(stmt.ReflectValue.Index(i))
		}
	}
}

func NewData(c *conf.Data) (*Data, error) {
	master := c.DbDsn
	if master == "" {
		master = "root:@tcp(127.0.0.1:3306)/novel?charset=utf8mb4&parseTime=True&loc=Local"
	}
	replica := c.DbDsnReplica
	if replica == "" {
		replica = master
	}
	db, err := gorm.Open(mysql.Open(master), &gorm.Config{})
	if err != nil {
		return nil, fmt.Errorf("open master db: %w", err)
	}
	// 主键改由应用层 snowflake 分配（表已去 AUTO_INCREMENT，见 sql/init.sql 迁移段）。
	// 同名字注册会覆盖而非叠加，多次 NewData 也安全。
	db.Callback().Create().Before("gorm:create").Register("snowflake:assign_id", assignSnowflakeID)
	// 存量库幂等建 outbox 表（新库同样由 sql/init.sql 创建）。
	if err := db.Exec(`CREATE TABLE IF NOT EXISTS novel_outbox (
  id          BIGINT UNSIGNED NOT NULL PRIMARY KEY,
  kind        VARCHAR(32)  NOT NULL,
  payload     VARCHAR(512) NOT NULL DEFAULT '',
  attempts    INT          NOT NULL DEFAULT 0,
  next_try_at DATETIME     NOT NULL DEFAULT CURRENT_TIMESTAMP,
  created_at  DATETIME     NOT NULL DEFAULT CURRENT_TIMESTAMP,
  KEY idx_next_try (next_try_at, id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`).Error; err != nil {
		return nil, fmt.Errorf("create outbox table: %w", err)
	}
	if err := db.Use(dbresolver.Register(dbresolver.Config{
		Replicas: []gorm.Dialector{mysql.Open(replica)},
	})); err != nil {
		return nil, fmt.Errorf("register replica: %w", err)
	}
	rdb := newRedis(c.RedisAddr)
	cache, err := NewCache(rdb)
	if err != nil {
		return nil, err
	}
	return &Data{DB: db, RDB: rdb, Cache: cache, ES: NewES(c.OpensearchAddr)}, nil
}

func newRedis(addr string) *redis.Client {
	if addr == "" {
		addr = "127.0.0.1:6379"
	}
	return redis.NewClient(&redis.Options{Addr: addr})
}

// WriteAudit 追加管理操作审计日志（best-effort，失败只记日志不阻断主流程）。
func WriteAudit(db *gorm.DB, ctx context.Context, adminID int64, action, targetType, targetID, detail string) {
	uid := adminID
	if err := db.WithContext(ctx).Create(&AuditLog{UserID: &uid, Action: action, TargetType: targetType, TargetID: targetID, Detail: detail}).Error; err != nil {
		log.Printf("audit: write failed action=%s target=%s/%s: %v", action, targetType, targetID, err)
	}
}
