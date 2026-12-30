# 边缘媒体存储配置与动态生命周期管理规范 (Storage Guidelines)

> 异构边缘 Linux 设备（RK3588、Jetson、昇腾、工控机）媒体存储安全、statfs 水位感知、外挂盘防穿透与双水位回差清理规约。

---

## 1. 媒体根路径组织与防穿透安全保护 (Fallthrough Protection)

### 1.1 标准目录结构

所有落盘媒体文件严格组织在统一的媒体根路径（`MediaDirectory`）下，禁止散落各处：

- `recordings/{camera_id}/{YYYY-MM-DD}/{HH-MM-SS}.mp4`：视频流持续与切片录像；
- `snapshots/{camera_id}/{YYYY-MM-DD}/{event_id}.jpg`：AI 推理告警抓拍图；
- `exports/{task_id}.mp4`：用户临时导出视频剪辑（受 TTL 管理）。

### 1.2 外挂盘掉线防穿透保护 (Fallthrough Hazard)

- **设备号绑定**：系统启动或修改配置时，通过 Linux `unix.Stat` 获取路径所在分区的设备号 `st_dev`，并与系统根分区 `/` 的设备号对比。
- **掉线锁定**：若配置的路径原本为独立外挂存储（`st_dev != root_st_dev`），在运行时若检测到 `st_dev == root_st_dev`（即外挂盘异常掉电脱机，目录裸露退化为根分区上的普通空文件夹），**必须立即触发防穿透锁定**：
  1. `EmergencyGate.CanWrite()` 原子置为 `false`；
  2. 健康状态置为 `StatusError`，上报严重告警；
  3. **严禁向该目录写入任何视频**，杜绝 4K 视频填满 eMMC 系统根分区导致设备变砖。

### 1.3 路径热切换与存储后端解耦 (Pluggable Hot-Switching)

- **存储后端可插拔**：系统支持本地文件存储（`local`）与兼容 S3 / MinIO 的对象存储（`s3`），由 `internal/filestore` 统一抽象。
- 用户修改存储路径或后端配置并保存成功后，`filestore.Manager` 热切换活动驱动；新写入路由至新存储。
- **历史本地媒体回落保障**：当从本地存储切换至远端对象存储时，`Manager` 保留旧本地媒体根作为只读回落存储（`OpenFallbackContent`），确保切换前已生成的本地录像与抓拍仍可正常预览回放。
- **可选后台迁移任务**：系统提供显式的 `POST /system/storage/migrate` 端点，基于 `asyncjob` 异步作业框架将本地媒体资产受控单向同步至对象存储；禁止隐式自动后台触发 TB 级全量跨盘搬迁。
- 更多详尽规范与生命周期契约见 [统一可插拔文件存储规范](./filestore-guidelines.md)。

### 1.4 媒体路径形态校验与底库文件直传契约

1. **底库人脸登记照文件直传**：
   - `POST /api/v1/persons/{id}/faces` 严格采用 `multipart/form-data` 直传，**不接受任何客户端路径字符串**；
   - 服务端经魔数嗅探后将图片落盘至配置的底库目录（默认 `<data.directory>/faces`）；
   - 数据库仅持久化服务端生成的**相对文件名** `{person_id}_{face_id}.ext`，读取时动态拼装；
   - **读取与删除一律经 `os.Root`**：`Service.OpenFaceImage` / `removeFaceFile` 把库里的相对名交给 `fileStore.Open`（Local 驱动内部 `os.OpenRoot(<facesDir>)`）解析，不再「先判前缀、再拼路径打开」—— 后者留给底库目录里一个符号链接就足以穿到目录外，而 `os.Root` 连绝对符号链接目标一起拒。历史行的绝对路径先做包含性判断，再收敛成相对名交给 root，绝不用拼装出的绝对路径直接 `open`；
   - **登记前置校验**：配置项 `[person].require_person_id_for_face_enrollment` 打开时（对外上报部署），未绑定 `person_id` 的人员**拒绝登记人脸**（`409 PERSON_ID_REQUIRED_FOR_ENROLLMENT`），因为无业务键的底照永远产不出可上报的记录；
   - 响应中回传该相对文件名（`Face.imagePath`），前端仅作展示，不得将其作为路径输入回传。
2. **路径形态防御性收敛规则**：
   若任何端点未来需接受文件路径引用，必须严格执行纵深形态校验，严禁裸路径入库：
   - 必须是已规范化的绝对路径（`filepath.IsAbs(p)` 且 `filepath.Clean(p) == p`，排除 `../`、`./`、`//`）；
   - 严格拒绝 NUL 字节，UTF-8 长度限制 ≤ 512 字节；
   - 必须包含根目录前缀断言（`strings.HasPrefix(cleanPath, cleanRoot)`），彻底杜绝目录穿越。

---

## 2. 双水位滞后回差清理引擎 (Dual-Watermark Hysteresis Cleaner)

### 2.1 滞后回差算法 (Hysteresis)

- **高水位激活 (High Watermark)**：默认 90%（范围 50%~95%）。磁盘使用率触碰高水位时，后台清理协程自动唤醒；
- **低水位休眠 (Low Watermark)**：默认 80%（范围 40%~85%）。清理协程持续淘汰旧文件，直到磁盘使用率降低至低水位以下，协程安全休眠；
- **缓冲带保护**：低水位与高水位之间至少保留 5%~10% 的缓冲带，彻底消灭“刚降 0.1% 又反复唤醒清理”的磁盘 I/O 剧烈震荡。

### 2.2 两阶段阶梯级联淘汰 (Two-Phase Priority Cascade)

触碰高水位、熔断或手动触发清理时，必须按两阶段顺序执行：

1. **Phase 1（TTL 超期负债出清，不受容量止点限制）**：
   1. `exports/` 中超过 `ExportsRetentionHours`（默认 48h）的切片；
   2. `recordings/` 中超过 `RecordingsRetentionDays`（默认 15 天）的录像；
   3. `snapshots/` 中超过 `SnapshotsRetentionDays`（默认 90 天）的普通快照。
   - 超期即出清；`SnapshotsRetentionDays` 是**上限**，不是「到点必删」。低于高水位时自动清理不启动，超期文件可以继续占用。
2. **Phase 2（容量压力阶梯淘汰，进入前先检查止点）**：
   4. 未过期录像按 mtime 由远及近 FIFO 淘汰；
   5. 未过期普通快照按 mtime 由远及近淘汰。
   - 每删除一个 unit 后检查止点；达到即退出。
   - `manual` 在健康盘（usage ≤ low）上不得先删一批未过期文件：Phase 2 进入前的预检查必须直接返回。
3. **记录组粒度**：快照按 `{dir}/{基名前缀}` 聚组（主图、`_crop`、`_face` 与 sidecar），整组原子删除；只有全部媒体文件都已删除或原本不存在时，才把前缀 ID 交给 DB 级联。组内任一文件删除失败时保留 DB 行并记 warn。
4. **正常阶段保护与 Phase 3 应急兜底**：告警抓拍的图片旁必须有 `.lock` 保护标记；Phase 1/2 中带有 `.lock` / `_locked` 标记或通过 `EvidenceGuard` 命中的高价值证据**严禁删除**。历史 alarm 图必须在升级时补锁；`EvidenceGuard` 出错时失败关闭。
   - **Phase 3（仅 `emergency` 应急且 Phase 2 已 `candidates_exhausted`）**：为避免无人值守边缘设备卡死在停写状态，按 mtime 由远及近淘汰**确实属于 `alarms` 表**的自动告警快照（连同 `.lock` sidecar），并在每条告警淘汰后立即释放不再被任何存活告警引用的独占 `evt-*.mp4` 事件录像片段（及剩余孤立 `evt-*.mp4`），达到止点即退出。
   - **人工永久豁免**：文件名含 `_locked` 的文件、以及非 `alarms` 表的 `.lock` 抓拍在 Phase 3 仍跳过；`emergencyReserveInfeasible`（阈值配置错误）时绝不进入 Phase 3。
   - **并发与故障关闭**：`ReferencedClipIDs` 出错时失败关闭并跳过对应片段删除，不得误删共享片段；`AlarmClipIDs` 出错时仅跳过本批即时联动删片段，后续兜底扫描仍会通过 `ReferencedClipIDs` 保护存活告警引用的片段。
   - ⚠️ **事件录像命名约束**：事件录像片段使用 `recordings/{camera_id}/{YYYY-MM-DD}/evt-{clip_id}.mp4`（`evt-` 用连字符而**禁止** `_`）。`cleaner.go` 的 `mediaPrefix` 以第一个 `_` 之前的字符串分组，`evt_` 会把同一目录所有片段归入同一清理组，导致一把 `.lock` 锁住整天片段。
5. **无法回收时**：Phase 3 耗尽后仍无法达到止点，必须记录 `stop_reason=candidates_exhausted` 与审计；emergency 下保持熔断是正确行为，不能假装恢复。

### 2.3 批次步进流控与礼貌避让 (Throttled Batch Deletion)

- 避免批量 `os.Remove` 持续持有 ext4 `jbd2` 日志锁导致视频写盘丢帧；
- 每次删除一个 Batch（如 20~30 个 unit）后，主动执行毫秒级让渡休眠（`time.Sleep(50ms)`）；
- Phase 2 的止点检查只能走**轻量 `statfs`**（`probeCapacity`），严禁每批调用完整 `InspectFS` 重新扫描 `/proc/mounts`；
- 每删除一个 unit 后检查止点，一旦达到立即退出，杜绝过度删除。

### 2.4 库表行的保留清理（不在本引擎内）

- 本引擎**只删文件**。Phase 1/2 中告警图片由 `.lock`/`EvidenceGuard` 保护；告警行也不由自动 pruner 删除。
- Phase 3 应急兜底淘汰了自动告警快照及其独占 `evt-*.mp4` 后，由 app 层通过独立的 `SetAfterEmergencyAlarmPrune` 回调调用 `record.Store.DeleteAlarmsByIDs` 删除对应 `alarms` 行并清理 `event_clips` 行（不混入 `deleteRecordsByIDs`），同时强制写 `WARN` 日志与系统审计（含数量、字节、淘汰截止时间）。
- `recognitions` / `captures` 普通行由 `internal/record.RetentionPruner` 处理：
  - TTL 巡检只在超过配置保留期且所有快照引用（全幅、裁剪/人脸图）均不存在时删除行；
  - 容量提前淘汰的快照由 app 层把已删除 ID 写入 `pending_snapshot_deletes` outbox，再由 record 按主键批量删除；成功后清 pending，失败/重启后由巡检重试。若 enqueue 失败，app 可退化为直接按主键删除并记录 error，TTL 巡检是最后兜底。不得用「未过期全表扫描 + os.Stat」代替，否则会误删「记录已建、图还没写完」的新抓拍。
- storage 清理成功后由 app 层触发 record 对账；找不到文件的旧记录会被移除，避免长期悬空引用。
- 行删除仍由 record 域执行，storage 不依赖 record；媒体删除仍由 storage 执行，record 不绕过其水位与锁保护策略。

---

## 3. 极限容量硬红线与系统熔断 (Emergency Write-Stop Gate)

### 3.1 熔断触发条件

任何视频写入协程在创建新切片前，必须调用 `storage.CanWrite() bool`：

- 用户可用空间占用 `usage = used / (used + free)` 达到 `EmergencyStopPercent`（默认 95%）；或
- 磁盘可用空间低于 `EmergencyStopMinMB`（默认 2048 MB，2GB）；或
- 发生只读挂载或外挂盘掉线。

口径说明：

- `free` 取 `statfs.Bavail`，`used` 取 `Blocks - Bfree`，因此 `used + free` 与 `df` 的 `Used + Avail` 同义；`TotalBytes` 只用于展示与安全上限封顶。
- 百分比向上取整，避免 `89.9%` 截断成 `89%` 错过 `high=90`。
- ⚠️ root 运行时 ext4 通常令 `Bavail == Bfree`，公式退化为 `used/total`；此时仍必须依赖 `EmergencyStopMinMB` 熔断与清理兜底，不能宣称高水位死区已消除。
- `EmergencyStopMinMB × 1.25` 必须在运行时小于卷容量；配置保存时必须拒绝，启动自检发现既有配置不满足时应记录告警。运行时若仍不可行（reserve ≥ 卷容量），Phase 2 直接停止并记 `candidates_exhausted`，**不得为了一个永远满足不了的 free 目标清空未过期媒体**；gate 保持熔断等待配置修正。

### 3.2 熔断后行为

- `CanWrite()` 立即返回 `false`，停止视频落盘写入；
- 记录 `STORAGE_EMERGENCY_STOP` 审计事件，状态切换为 `emergency_stopped`；
- 保护底层 SQLite WAL 数据库和操作系统关键进程免遭 `ENOSPC` 崩溃；
- **熔断期间仍执行清理**：`Service.tick()` 在 `warning` 与 `emergency_stopped` 都会启动 prune；emergency 使用 `PruneTriggerEmergency`，不走高水位门槛。
- **应急止点必须同时覆盖两个触发分支**：`free >= EmergencyStopMinMB × 1.25` **且** `usagePercent < HighWatermarkPercent`。只满足 free 条件时若 usage 仍高于 emergency 百分比，gate 不会解除；只满足 usage 条件时若 free 仍低于 min-free，同样不会解除。
- 进入 Phase 2 前先检查止点；若已满足则只记审计，不先删一批文件。
- 清理结束后 `RefreshStatus`，由 gate 产生 resume 边沿；若候选耗尽仍无法同时满足两个止点，保持熔断并记录 `stop_reason=candidates_exhausted`，不得假装恢复。
- 同一份预算也供运行日志使用：宿主通过 `EmergencyGate.RegisterObserver` 订阅 `canWrite` 翻转，熔断期间把运行日志地板抬到 `warn`，恢复时撤销（见 `logging-guidelines.md` §3.0.2）。
- 当清理协程或运维清理使可用空间恢复安全水位后，自动解除熔断并恢复录像。

`RegisterObserver` 是**追加式**观察者，只能观察 `canWrite` 的**边沿**：`Evaluate` 每个轮询周期都会执行，每次翻转各上报一次，稳定态零上报。`SetCallbacks` 仍只服务审计，不得被第二个消费者覆盖。观察者在门锁释放后调用，允许回调进入门（审计路径即如此）。

---

## 4. 跨平台开发与编译隔离

- Linux 生产环境依赖 `golang.org/x/sys/unix`（`unix.Statfs` 与 `unix.Stat`），使用 `//go:build linux` 严格隔离；
- 非 Linux 宿主（macOS / Windows）提供 `inspector_fallback.go`（`//go:build !linux`），支持开发者离线编写代码与执行测试；
- 核心算法（`gate.go`, `cleaner.go`, `service.go`）依赖 `PathInspector` 接口，必须配合 Mock 探针进行 100% 确定性的并发与水位边界测试。

---

## 5. 媒体读取路径的掉盘穿透校验（读侧，与写侧熔断严格区分）

> 适用于 `internal/mediafile` 这类**只读**消费媒体根的服务。写侧的 `CanWrite()` 熔断规则见 §3，两者**不可互相复用**。

### 5.1 读侧必须放行的场景（易错点）

`CanWrite() == false` **不代表**读取应当被拒绝。以下场景读取必须放行：

- **空间不足熔断**：用户正是要审核旧证据，读被拒等于把设备上的数据锁死；
- **只读挂载**：只读传输本来就不写；
- **媒体根位于系统根文件系统**（默认配置 `MediaDirectory = "data/media"`）。

### 5.2 掉盘穿透判定：与「媒体根自采快照」比对

**禁止**写成 `stats.DeviceID != expectedDeviceID`。`storage.Service` 的 `expectedDeviceID` 是**未导出**字段，且**只在外挂盘场景才被赋值**（根文件系统时保持 `0`），因此该判定在默认配置下**恒真**，会把每一次读取都判为掉盘。

正确口径是服务自己采集快照：

```text
建/换句柄时：selfDev = 媒体根当时的 st_dev
请求期（仅建句柄时）：
    selfDev != rootDev 且 stats.DeviceID == rootDev  → 拒绝（外挂盘掉线，裸退到根分区）
    否则                                              → 放行
```

即：只有「原本不在根设备上，现在解析到了根设备」才是穿透。媒体根本来就在根设备上时**不做掉盘判定**。

⚠️ 该规则与 `service.go` 的 `RefreshStatus` dismount 判定**同构**，但**不得读取其私有状态**。

### 5.3 校验时机：只在建/换句柄时，不在请求热路径

`DefaultPathInspector.InspectFS` 会做 `MkdirAll` + `Stat` + `Statfs`，并经 `findMountInfoLinux` **每次 `os.Open("/proc/mounts")` 全行扫描**。一次视频预览会产生数十至数百次 Range 请求，把该校验放在热路径上是纯浪费（边缘设备 CPU 敏感）。

挂载/卸载必然使已持有的目录 fd 失效，因此「句柄仍可用」本身就是「设备未变」的强证据，建句柄时校验一次即可。

### 5.4 非 Linux 宿主必须跳过该校验

`storage` 仅在 Linux 实现真实遥测；非 Linux 是 `inspector_fallback.go` 的**合成常量**（device = 1、fstype = "simulated"）。若把合成设备号与 `os.Root.Stat` 返回的**真实** `st_dev` 相比，会在开发机上产生**假掉盘**并拒绝一切读取。用编译期常量（如 `deviceTelemetryIsReal`）门控，并把判定本身抽成纯函数以便在任意平台测试。

### 5.5 `st_dev` 比较只能用 `Dev` 字段

`syscall.Stat_t` 含嵌套数组（含时间戳纳秒字段），结构体 `==` 会**比较全部字段**，同一目录两次 `Stat` 结果为 `false`。必须只比 `Dev`。
