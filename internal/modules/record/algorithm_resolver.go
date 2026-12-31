package record

import (
	"context"
	"sync"
	"time"

	"go.uber.org/zap"
)

// AlgorithmSnapshot 是算法身份在感知记录里的冗余快照。
//
// 为什么不存引用而是快照：算法包可以被卸载，卸载后 algorithms 行消失，
// 而历史证据必须继续回答「这批告警是哪个算法产生的」。这与 person_name /
// gallery_image_path 冗余人脸底库信息的理由完全一致（database-guidelines §63）。
type AlgorithmSnapshot struct {
	ID      string
	Name    string
	Version string
}

// algorithmCacheTTL 是算法身份快照的缓存有效期。
//
// 抓拍/告警是高频事件，每条记录都查一次 algorithms 表属于无谓放大（一次
// 1080p 检测结果可能含十几个目标）。而算法身份几乎不变（只在安装/升级/
// 卸载时变化），因此用短 TTL 缓存即可。
//
// ⚠️ TTL 必须短：算法升级会改 name/version，缓存太久会让升级后头几分钟的
// 记录打上旧版本号。5 秒远小于任何有意义的观察窗口。
const algorithmCacheTTL = 5 * time.Second

// AlgorithmSnapshotReader fetches immutable algorithm identity rows owned by algo/catalog.
type AlgorithmSnapshotReader interface {
	FindSnapshotsByIDs(ctx context.Context, ids []string) ([]AlgorithmSnapshot, error)
}

// AlgorithmResolver 把算法 ID 解析成可冗余写入的名称与版本。
//
// 通过窄只读接口从装配层注入 algo/catalog.Store，而不是依赖 algorithm.Service，
// 因此 record 仍不与算法监督者的启停生命周期绑定，同时消除对 algorithms 表的直查。
type AlgorithmResolver struct {
	reader AlgorithmSnapshotReader
	logger *zap.Logger

	mu       sync.RWMutex
	cached   map[string]AlgorithmSnapshot
	cachedAt time.Time
}

// NewAlgorithmResolver 构造算法身份解析器。纯构造函数，不查库。
func NewAlgorithmResolver(_ *Store, logger *zap.Logger) *AlgorithmResolver {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &AlgorithmResolver{logger: logger}
}

// AttachSnapshotReader installs the read-only algorithm identity reader. Assembly-time only.
func (r *AlgorithmResolver) AttachSnapshotReader(reader AlgorithmSnapshotReader) error {
	if reader == nil {
		return ErrNilDependency
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.reader != nil {
		return ErrAlreadyAttached
	}
	r.reader = reader
	return nil
}

// resolveAlgorithmSnapshots 批量解析算法 ID → 快照。
//
// 返回的 map 中缺失的 key 表示「该 ID 不对应任何在册算法」：调用方应写入
// 空名称而不是报错 —— 记录本身必须落库，来源标注的完整性是次级信息。
func (r *AlgorithmResolver) resolveAlgorithmSnapshots(ctx context.Context, ids []string) map[string]AlgorithmSnapshot {
	result := make(map[string]AlgorithmSnapshot, len(ids))
	if r == nil || len(ids) == 0 {
		return result
	}

	// 先取缓存
	r.mu.RLock()
	reader := r.reader
	fresh := time.Since(r.cachedAt) < algorithmCacheTTL && r.cached != nil
	cached := r.cached
	r.mu.RUnlock()
	if reader == nil {
		return result
	}

	missing := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		if fresh {
			if snap, ok := cached[id]; ok {
				result[id] = snap
				continue
			}
		}
		missing = append(missing, id)
	}

	if len(missing) == 0 {
		return result
	}

	// 缓存未命中：通过注入的只读接口查库（只取不可变的三列）
	rows, err := reader.FindSnapshotsByIDs(ctx, missing)
	if err != nil {
		// 查询失败只降级不报错（记录必须落库），但不能完全无声：用 Debug 是因为
		// 这条路径按帧触发，DB 真不可用时其它写路径会先喊出来。
		r.logger.Debug("algorithm snapshot query failed", zap.Error(err))
		return result
	}

	// 刷新缓存：把本次查到的结果并入（刻意不缓存「查不到的 ID」，
	// 否则刚安装的算法会被持续判为不存在直到 TTL 过期）
	r.mu.Lock()
	next := make(map[string]AlgorithmSnapshot, len(cached)+len(rows))
	if fresh {
		for k, v := range cached {
			next[k] = v
		}
	}
	for _, row := range rows {
		snap := AlgorithmSnapshot{ID: row.ID, Name: row.Name, Version: row.Version}
		next[row.ID] = snap
		result[row.ID] = snap
	}
	r.cached = next
	r.cachedAt = time.Now()
	r.mu.Unlock()

	return result
}
