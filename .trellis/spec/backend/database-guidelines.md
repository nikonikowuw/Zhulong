# SQLite 与 GORM 数据库开发规范

> 版本化迁移、连接 PRAGMA、时序索引、外键语义与 `gorm.G[T]` 约定。**代码权威源**：
>
> - `internal/platform/database/{store,store_test}.go`、`internal/platform/database/migrations/`
> - `internal/modules/record/pagination_test.go`、`internal/platform/idutil/`

---

## 1. 版本化迁移（禁 `AutoMigrate`）

- `golang-migrate` 在 `schema_migrations` **只记版本号，不校验文件内容**：**已交付迁移只读**（改写正文对现场库不生效），只能追加新迁移；同分支未交付迁移可就地改并重置开发库。
- 编号从 `000001` 严格递增不复用，`up.sql` / `down.sql` 成对（`down` 逆序 `DROP`）；迁移失败**阻断启动**；改表同步迁移 SQL 与 GORM Tag。

---

## 2. 连接池与 PRAGMA

统一由 `internal/platform/database/store.go` 的 `sqlitePragmas()` 构造（单连接 `SetMaxOpenConns(1)`、`SetMaxIdleConns(1)`、`NowFunc` 返回 UTC）：

- `journal_mode=WAL` · `busy_timeout=5000` · `foreign_keys=on` · **`synchronous=NORMAL`**（eMMC/SD 下 `FULL` 每次提交 fsync，吞吐相差数十倍）· **`cache_size=-32768`**（32 MiB，边缘板勿盲目调至 128 MiB+）。
- **静默忽略风险**：驱动不报错忽略拼错的 PRAGMA；改参数**必同步** `TestOpenAndMigrateAppliesConnectionPragmas` 读回断言实际生效值。
- 高频写入走 `CreateInBatches(_, 100)`，单条 `Create` 仅用于低频管理。

---

## 3. 时间、索引与外键硬规则

- **UTC 存储**：绝对时刻统一 UTC `time.Time`（`CURRENT_TIMESTAMP` 仅秒精度，亚秒依赖 GORM 写入）。
- **感知主时间戳 `captured_at`**：取视频帧物理抓拍绝对 UTC，禁取入库墙上时间。
- **排序键完整进索引**：`(camera_id, captured_at DESC, id DESC)` 与 `(captured_at DESC, id DESC)`；`internal/modules/record/pagination_test.go` 用 `EXPLAIN QUERY PLAN` 断言**无 `TEMP B-TREE`**。
- **快照读一致性**：分页 `COUNT(*)` 与 `LIMIT/OFFSET` 放同一读事务（`Store.listInReadSnapshot`）；**禁用 `COUNT(*) OVER ()`**（会物化全集且空页无 total）；对 `PageSize <= 0` 做零值防御（**GORM `Limit(0)` = 不加 LIMIT**）。
- **引用完整性三条硬规则**：
  1. **可空外键用 `NULL` 不用 `""`**：SQLite 对空串仍校验父表存在，导致整条静默插失败（内部用 `*string`）。
  2. **`algorithm_id` 与 `person_id` 用 `ON DELETE SET NULL` + 写入时快照**（卸工具不毁历史，禁读时 join 补全）。
  3. **`camera_id` 用 `ON DELETE CASCADE`**（删源头即无物理载体，禁在业务层手删子行）。
- **对外业务键与内部主键分列**：`recognitions.person_id` 只存内部主键 `persons.id`（承外键）；`person_external_id` 存写入时快照的业务键（承上报）。**绝不**把底库 IPC 的 `person_id` 业务键直写外键列（必经 `matched_face_id` 反查 `person.Store.ResolveGalleryFaces`，由装配层经 `GalleryFaceReader` 注入 `record.Service`）；未绑定留空串，**禁回退内部主键**。
- **表归属与跨表直查约束**：业务包只读写自有表，跨表查询优先下沉至所有者 Store 并经窄接口 `Attach*` 注入。`TestArchTableOwnershipAndAppPurity` 阻断新增跨包 `.Table()` / `TableName()`，仅保留 `algo/catalog/impact_store.go`（5 条，卸载弹窗单事务三表 `COUNT` 一致快照）与 `modules/task/store.go`（1 条，`algorithms.compute_cost` 事务内算力预算校验）共 6 条豁免。
- **外部键条件唯一 + 不可变**：可空、建 `UNIQUE ... WHERE col IS NOT NULL`，允许 NULL→值一次性补录，已赋值禁改写（409）。
- **代理主键统一 ULID**：动态 `TEXT PRIMARY KEY` 实体一律 `internal/platform/idutil.New()`（防 UUIDv4 随机串导致 B-Tree 高频页分裂）；纯内部追加表保留 `INTEGER PRIMARY KEY AUTOINCREMENT`。

---

## 4. 事务死锁与 `gorm.G[T]` 陷阱

- **⚠️ `MaxOpenConns=1` 下事务内再取连接 = 永久挂死（无报错无超时）**：事务闭包内**只能用传入的 `tx`**，严禁调用任何内部再取 `s.db(ctx)` 的 Store 方法（共享逻辑抽成接收 `db *gorm.DB` 的私有 helper）。
- **短事务**：严禁在事务内调 CGO 或网络 I/O；查询必传 `.WithContext(ctx)`（禁 `context.Background()`）。
- **全面使用 `gorm.G[T]`**（不可变构建器，消除 SQL 污染）：领域保持专属 `*Store` 接口，拒绝大一统 `BaseStore[T]`；空切片归一化为 `[]Model{}` 防序列化 `null`；乐观锁用 `clause.Locking{Strength: "UPDATE"}`。
- **⚠️ 布尔列禁标 `gorm:"default:true"`**：否则显式写入 `false` 会被 GORM 省略列名并被 SQLite `DEFAULT 1` 静默改写回 `true`；结构体更新布尔列必用 `Select(...)` 显式列出列名。
