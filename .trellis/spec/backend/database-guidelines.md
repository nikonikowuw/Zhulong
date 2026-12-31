# SQLite 与 sqlc / goose 数据库开发规范

> 版本化迁移（`pressly/goose/v3`）、`sqlc` + `database/sql`、连接 PRAGMA、时序索引与外键语义。**代码权威源**：
>
> - `internal/platform/database/{store,store_test,migrations,migrations_test,sql}.go`
> - `internal/platform/database/migrations/`（全局唯一 schema 时间线）
> - 各模块 `<module>/internal/sqlcgen/`（`queries.sql` + 生成代码，由 Go `internal/` 隔离）
> - `sqlc.yaml`、`internal/modules/record/pagination_test.go`、`internal/platform/idutil/`

---

## 1. 版本化迁移（`goose/v3`，禁 `AutoMigrate`）

- 使用 `github.com/pressly/goose/v3`（版本表 `goose_db_version`），**已交付迁移只读**，只能追加新迁移；同分支未交付迁移可就地改并重置开发库。
- 编号从 `000001` 严格递增不复用（保留历史 `000026` 空号），每个迁移为单个 `00000N_name.sql` 文件，含 `-- +goose Up` / `-- +goose Down` 段（`Down` 逆序还原）；迁移失败**阻断启动**。
- `migrations.go` 复用 `Store` 持有的 `*sql.DB`，**不得**调用 `provider.Close()`（否则会关掉调用方连接池）。
- 改表后同步更新对应模块的 `<module>/internal/sqlcgen/queries.sql`，运行 `sqlc generate`，确保 `sqlc diff` 为空。

---

## 2. 连接池与 PRAGMA

统一由 `internal/platform/database/store.go` 的 `sqlitePragmas()` 构造（单连接 `SetMaxOpenConns(1)`、`SetMaxIdleConns(1)`，直接 `sql.Open("sqlite3", dsn)`，复用 `github.com/mattn/go-sqlite3`）：

- `journal_mode=WAL` · `busy_timeout=5000` · `foreign_keys=on` · **`synchronous=NORMAL`**（eMMC/SD 下 `FULL` 每次提交 fsync，吞吐相差数十倍）· **`cache_size=-32768`**（32 MiB，边缘板勿盲目调至 128 MiB+）。
- **静默忽略风险**：驱动不报错忽略拼错的 PRAGMA；改参数**必同步** `TestOpenAndMigrateAppliesConnectionPragmas` 读回断言实际生效值。
- 批量写入放进单个 `database.WithTx(ctx, db, func(tx *sql.Tx) error { ... })` 事务，避免逐行提交放大 fsync/事务开销。

---

## 3. 时间、索引与外键硬规则

- **UTC 存储**：绝对时刻统一 UTC `time.Time`（写入前显式 `.UTC()`；`CURRENT_TIMESTAMP` 仅秒精度）。
- **感知主时间戳 `captured_at`**：取视频帧物理抓拍绝对 UTC，禁取入库墙上时间。
- **排序键完整进索引**：`(camera_id, captured_at DESC, id DESC)` 与 `(captured_at DESC, id DESC)`；`internal/modules/record/pagination_test.go` 用 `EXPLAIN QUERY PLAN` 断言**无 `TEMP B-TREE`**。
- **快照读一致性**：分页 `COUNT(*)` 与 `LIMIT/OFFSET` 放同一只读事务（`db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})`）；**禁用 `COUNT(*) OVER ()`**（会物化全集且空页无 total）；对 `PageSize <= 0` 做零值防御，防无 `LIMIT` 整表加载。
- **引用完整性三条硬规则**：
  1. **可空外键用 `NULL` 不用 `""`**：SQLite 对空串仍校验父表存在，导致整条静默插失败（domain model 用 `*string`，`sqlcgen` 用 `sql.NullString`）。
  2. **`algorithm_id` 与 `person_id` 用 `ON DELETE SET NULL` + 写入时快照**（卸工具不毁历史，禁读时 join 补全）。
  3. **`camera_id` 用 `ON DELETE CASCADE`**（删源头即无物理载体，禁在业务层手删子行）。
- **对外业务键与内部主键分列**：`recognitions.person_id` 只存内部主键 `persons.id`（承外键）；`person_external_id` 存写入时快照的业务键（承上报）。**绝不**把底库 IPC 的 `person_id` 业务键直写外键列（必经 `matched_face_id` 反查 `person.Store.ResolveGalleryFaces`，由装配层经 `GalleryFaceReader` 注入 `record.Service`）；未绑定留空串，**禁回退内部主键**。
- **表归属与跨表直查约束**：业务包只读写自有表，跨表查询优先下沉至所有者 Store 并经窄接口 `Attach*` 注入。`TestArchTableOwnershipAndAppPurity` 阻断新增跨包表访问，仅保留 `algo/catalog/impact_store.go`（卸载弹窗单事务三表 `COUNT` 一致快照）与 `modules/task/store.go`（`algorithms.compute_cost` 事务内算力预算校验）两处豁免。
- **外部键条件唯一 + 不可变**：可空、建 `UNIQUE ... WHERE col IS NOT NULL`，允许 NULL→值一次性补录，已赋值禁改写（409）。
- **代理主键统一 ULID**：动态 `TEXT PRIMARY KEY` 实体一律 `internal/platform/idutil.New()`（防 UUIDv4 随机串导致 B-Tree 高频页分裂）；纯内部追加表保留 `INTEGER PRIMARY KEY AUTOINCREMENT`。

---

## 4. `sqlc`、事务与参数化 SQL 约定

- **领域 store 依赖 `database.SQLProvider`**：通过 `SQLDB() *sql.DB` 获取连接池；禁止在业务包直接依赖 `*sql.DB` 构造或恢复 GORM。
- **静态 CRUD / Upsert / 聚合走 `sqlcgen`**：每个模块在 `<module>/internal/sqlcgen/queries.sql` 维护自有查询并生成到同目录（Go `internal/` 物理禁止跨模块直接 import）；`SELECT` 列顺序尽量与建表一致以复用生成的表结构体。
- **复杂动态查询保留参数化 `database/sql`**：带可选多条件过滤、动态 CTE（如 `record` 的 `recognitionDedupCTE`）或 SQLite `sqlc` parser 不支持的语法（如 `LIKE ? ESCAPE '\'`），直接写参数化 `database/sql`，避免 `sqlc.narg` 破坏索引命中。
- **SQLite `sqlc` 细节**：
  - `INSERT` 前在 Go 代码显式填充列默认值（如 `'{}'`、`'[]'`、`'local'`、`'rtsp'`）。
  - SQLite `INTEGER` 列会映射为 `int64`；`COALESCE(SUM(...), 0)` / `COUNT(*)` 在需要强类型 `int64` 时显式 `CAST(... AS INTEGER)`。
  - 冲突判断统一使用 `database.IsUniqueConstraintError(err)`（校验 `sqlite3.ErrConstraintUnique` / `ErrConstraintPrimaryKey`）。
- **⚠️ `MaxOpenConns=1` 下事务内再取连接 = 永久挂死（无报错无超时）**：事务统一走 `database.WithTx(ctx, db, func(tx *sql.Tx) error { ... })`，闭包内**只能使用 `sqlcgen.New(tx)` 或 `tx`**，严禁再调用内部取 `s.db()` 的 Store 方法。
- **短事务与上下文**：严禁在事务内调 CGO 或网络 I/O；所有数据库调用必传 `*Context(ctx)` 方法（禁 `context.Background()`）。
