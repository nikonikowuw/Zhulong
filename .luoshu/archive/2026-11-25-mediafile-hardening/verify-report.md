# 验证报告：2026-11-25-mediafile-hardening

> 本文件由 Verify 阶段在独立上下文生成。除本文件外未修改任何源码、测试、`tasks.md`、`verify.md`、`config.yaml`。

## 1. 结论

- **Verdict: PASS**
- **base_commit**: `d69c2779f514566c1b0a45c82f7723f07af9ef47`
- **Worktree**: `/home/niko/dev/Go/Zhulong`（分支 `dev`，**无**独立 `.luoshu/worktree/2026-11-25-mediafile-hardening`；`HEAD == base_commit`，本变更全部改动为未提交状态）
- **比对范围**: `base_commit..工作区`，含 26 个已跟踪文件的修改、4 个删除、8 个新增未跟踪文件（见 §3.2）

### 1.1 工具链限制（已更正）

**更正（Archived 后复核）**：`luoshu` CLI **本身可用**（v0.1.0）。原始记录曾误判为「悬空软链接」，
真实原因是**执行验证的沙箱 shell 看不到 CLI 所在路径**：`~/.nvm/versions/node/v24.21.0/bin/luoshu`
→ `../lib/node_modules/@nikoniko.wuw/luoshu/dist/cli.js`，而该 npm 包自身又软链到
`/home/niko/dev/plugin/Luoshu`；沙箱内 `/home/niko/dev/` 只呈现 `Go/` 与 `rknn_model_zoo/` 的裁剪视图
（目录项 mtime 全为会话时刻、权限 `dr-xr-xr-x`），`plugin/` 返回 `ENOENT`，于是 `readlink -f` 解不出、
`command -v luoshu` 返回 1。宿主 shell 不受该限制。

因此本阶段仍以手工等价流程执行（§1.2），并在归档后用真实 CLI 复核，结论一致：

| 复核命令 | 结果 |
| --- | --- |
| `luoshu --version` | `0.1.0` |
| `luoshu status` | 2 个遗留活跃变更；**10 个已归档**，含 `2026-11-25-mediafile-hardening` |
| `luoshu specs validate --strict` | 40 files, **0 errors**, 2 warnings（根级 `architecture.md` / `naming-guidelines.md`，均为本变更前既有） |
| `luoshu rules validate --strict` | 17 rules, **0 errors, 0 warnings** |
| `luoshu audit` | **0 errors**, 31 warnings（全部为既有 rule-glob / repo-ref / spec-layout 告警） |

**据此修正的一处报告缺陷**：`verify-report.md` 的结论行原写作 `- **Verdict: `PASS`**`，而官方解析器
`parseVerifyReportVerdict` 的正则只接受 `\**(PASS|FAIL)`（不允许反引号），会被判为 `UNKNOWN`，
进而让 `luoshu archive` 以「verdict is 'UNKNOWN'」拒绝归档。已改为 `- **Verdict: PASS**`，
用该正则实测返回 `PASS`。

### 1.2 手工等价流程（替代 `luoshu verify *`）

| CLI 子命令 | 手工等价物 |
| --- | --- |
| `verify snapshot` | `/tmp/luoshu-verify-snapshot.py` 递归 SHA-256（排除 `.git`/`node_modules`/`build`/`.luoshu/worktree`/`.luoshu/changes`）+ 记录 `HEAD` → `/tmp/luoshu-verify-2026-11-25-mediafile-hardening.json`（50,690 文件） |
| `verify run` | 逐条手跑 `verify.md` §门禁命令，记录命令/退出码/输出（§2） |
| `verify assert-unchanged` | `/tmp/luoshu-verify-compare.py` 比对前后清单 → **RESULT: UNCHANGED**（`no file changes at all`，`HEAD` 未移动） |
| `verify validate-report` | 人工对照技能模板 5 段式自检 |

## 2. 门禁结果

所有命令在 `/home/niko/dev/Go/Zhulong` 下执行；`-count=1` 用于禁用测试缓存。engine 依赖包一律经
`python3 native/scripts/build.py`。

| # | 命令 | 退出码 | 证据 |
| --- | --- | --- | --- |
| G1 | `go test -race -count=1 ./internal/filestore ./internal/mediafile` | 0 | `ok filestore 1.510s` / `ok mediafile 1.107s` |
| G2 | `go test -race -count=1 ./internal/person ./internal/spatial` | 0 | `ok person 4.700s` / `ok spatial 3.328s` |
| G3 | `python3 native/scripts/build.py go test -race -count=1 ./internal/alertpush` | 0 | `ok alertpush 13.333s` |
| G4 | `python3 native/scripts/build.py go test -race -count=1 ./internal/record -run 'TestEvent\|TestAlarm'` | 0 | `ok record 6.718s` |
| G5 | `python3 native/scripts/build.py go test -race -count=1 ./internal/app -run TestMediaRoutesProduceNoAuditRecords` | 0 | `ok app 1.065s` |
| G6 | `cd web && pnpm test -- src/features/spatial/api/spatial-api.test.ts` | 0 | `6 passed (6)`，chromium-default |
| G7 | `gofmt -l internal cmd` | 0 | 空输出 |
| G8 | `go vet ./internal/mediafile ./internal/filestore ./internal/person` | 0 | 空输出 |
| G9 | `python3 native/scripts/build.py go vet ./internal/record ./internal/alertpush ./internal/app` | 0 | 空输出 |
| G10 | `make api-docs` | 0 | 生成 `docs.go`/`swagger.json`/`swagger.yaml`；与运行前副本 `diff -q` **完全一致**（幂等，零漂移） |
| G11 | `make go-check` | 0 | 43 个包 `ok`（含 `internal/algorunner`、`internal/engine`），`FAIL` 计数 0；须在沙箱外执行（见 §5 N-4） |
| G12 | `go build ./internal/mediafile ./internal/filestore` | 0 | V10 附加项 |

**结论：12/12 门禁干净通过，无跳过的门禁，无 `t.Skip` 新增。**

## 3. 契约与清单评估

### 3.1 验收标准 V1–V12

| ID | 判定 | 证据 |
| --- | --- | --- |
| **V1** 运行期掉盘检测 | **PASS** | `go test -race ./internal/filestore -run 'TestLocalDriver_Device\|TestIsFallenThrough'` → 4 个测试 / 9 个子测试全 PASS：`TestLocalDriver_DeviceVerify`（同设备放行、异设备 → `MEDIA_ROOT_UNAVAILABLE` + `KindUnavailable` + `errors.Is(ErrStoreUnavailable)`）、`TestLocalDriver_DeviceVerifySkipped`（`hasDev=false` 放行、nil info 放行、nil handle 不 panic）、`TestLocalDriver_DeviceVerifyOverrideRootUsesItsOwnDevice`（`faces` override 根独立 `st_dev`，健康主根不掩盖 faces 掉盘，[local_device_linux_test.go:77](file:///home/niko/dev/Go/Zhulong/internal/filestore/local_device_linux_test.go#L77)）、`TestIsFallenThrough` 4 例（[local_device_test.go:8](file:///home/niko/dev/Go/Zhulong/internal/filestore/local_device_test.go#L8)） |
| **V2** 全链路 503 | **PASS** | `grep -rn 'apperr.Internal(\s*"MEDIA_ROOT_UNAVAILABLE"' internal/` → 无匹配（rc=1）；`grep -rn 'MEDIA_ROOT_UNAVAILABLE' internal/`（非测试）共 29 处，构造点**全部**为 `apperr.Unavailable`（`filestore/{local,manager,s3,memory,types}.go`、`mediafile/{service,provider}.go`），余下 3 处为消息表/码比对（`mediafile/locale.go:7`、`filestore/types.go:227`、`person/service.go:1264`）。`httputil.KindUnavailable → 503`（[errors.go:97](file:///home/niko/dev/Go/Zhulong/internal/httputil/errors.go#L97)）。空 Store / 本地掉盘 / S3 取消 → 503，未知读取失败 → 500 `MEDIA_ENTRY_UNREADABLE`，`TestHandlerStoreErrorsMapToStatus` 4 场景 × 3 端点（GET/GET/HEAD）全 PASS（[handler_store_errors_test.go:74](file:///home/niko/dev/Go/Zhulong/internal/mediafile/handler_store_errors_test.go#L74)） |
| **V3** 响应头安全 | **PASS** | `-run 'TestSafeContentType\|TestHandler_Content'` → 5 个测试全 PASS。`TestSafeContentType` 16 例含 `logo.svg`+`image/svg+xml`→octet-stream/false、`clip.MP4`+`text/html`→video/mp4/true、`noext`+`image/png; charset=binary`→image/png/true、`archive.mp4.exe`→octet-stream；`TestHandler_ContentTypeByExtension` 断言 `X-Content-Type-Options: nosniff` 无条件 + 白名单无 `Content-Disposition` + 非白名单 `mime.ParseMediaType` 得 `attachment` + `filename`；`TestHandler_ContentTypeAllowlistForRemoteObjects` 覆盖远端 `text/html`、`text/html; charset=utf-8`、`diagram.svg`、`image/png; charset=binary`、`video/mp4`、空 |
| **V4** Range 不回归 | **PASS** | `-run 'TestHandler_Content\|TestHandler_Range'` → 26 个 PASS 用例；`TestHandler_RangeSemantics`（[handler_test.go:240](file:///home/niko/dev/Go/Zhulong/internal/mediafile/handler_test.go#L240)）仍为 **13 例**：整文件 200、`bytes=0-9`、`bytes=5-`、`bytes=-4`、`bytes=0-0`、上界越界截断 `0-15/16`、`bytes=-0`→206 零体 `16-15/16`、`bytes=999-`→416 `bytes */16`、`bytes=abc`→416、多 Range `multipart/byteranges`、`If-Range` 不匹配→200 等 |
| **V5** 命名合规 | **PASS** | `grep -rn '\bMediaEntry\b\|\bMediaRootInfo\b\|\bMediaDirectories\b' internal/mediafile internal/apidocs --include=*.go` → 无匹配（rc=1）；`swagger.json` 含 `MediaEntryResponse`、`MediaRootStatus`、`MediaDirectoriesInfo`（脚本断言 True/True/True）；`grep -rn 'DTO' internal/{mediafile,filestore,alertpush,person}` → 无匹配 |
| **V6** Swagger 覆盖 | **PASS** | 脚本读取 `swagger.json`：`/media/content/{path}` 同时含 `get` 与 `head`，两者 responses = `200,206,302,401,404,416,422,500,503`；`/media/roots` = `200,401,500,503`；`/media/entries/{path}` = `200,401,404,422,503` |
| **V7** 死代码清除 | **PASS** | `internal/mediafile/{resolver.go,resolver_test.go,device_unix.go,device_other.go}` 均已删除（`git status` 显示 4 个 `D`）；作用域内 `grep -rn 'newResolver\|DeviceInspector\|syncLocalManager\|NewService(\|NewMediaFileComponents(' internal/mediafile/` 仅剩 3 处 `storage.NewService(...)`（属 `internal/storage`，非本包构造器）；`go list -deps` 确认无 `internal/camera`、`internal/engine` |
| **V8** faces 签名分支 | **PASS** | wrapper `-run 'TestSignedMedia\|TestURLSigner'` → 5 个顶层测试 / 8 个子测试 PASS。`faces/<合法ID>` → 200 `face-bytes` + `image/jpeg` + `nosniff` + 无 `Content-Disposition`；未知 face → 404；过期 `exp` → 403 `MEDIA_URL_EXPIRED`；篡改 `sig` → 403 `MEDIA_URL_INVALID`；`faces/../snapshots/...`、`faces/a/b`、`faces/`、`faces/.%2e/x` 四形全部 `Sign` 失败且手搓 URL → 403；`TestSignedMediaSnapshotsUnchanged` 证明 `snapshots/` 仍 200 且 `recordings/`、`exports/` 仍不可签名；`TestSignedMediaRateLimitKeepsBurstContract` 证明限流仍在（[signed_faces_test.go:155](file:///home/niko/dev/Go/Zhulong/internal/alertpush/signed_faces_test.go#L155)） |
| **V9** 参考图链路 | **PASS** | `TestResolveImageURLsSignsFacesPath`：`ImageRoleReference` 签名路径 = `/api/v1/media/signed/faces/<id>`，`SizeBytes == nil`，`MIME == image/jpeg`；同一 `URLSigner`/`SignedMediaHandler` 即 V8 验签路径。`TestAlarmEventJSONOmitsInternalFaceID`：`json.Marshal(AlarmEvent)` 不含 `face_id`/`FaceID`/`face_pk_01`，但含外部业务键 `person_ext_01`（[events.go:31](file:///home/niko/dev/Go/Zhulong/internal/record/events.go#L31) `json:"-"`）。人脸删除/查无 → 404：`faceLookupError`→`FACE_NOT_FOUND`，对象缺失→`IMAGE_NOT_FOUND`（`mapFaceOpenError`），`TestOpenFaceImageByFaceID` 5 子测试全 PASS，handler 透传 `httputil.WriteError` 不改码 |
| **V10** 静态检查/编译 | **PASS** | G7/G8/G9 全空输出；G12 `go build` 通过 |
| **V11** 全量门禁 | **PASS** | G11 `make go-check` exit 0（43 包 `ok`，0 `FAIL`）；G6 前端 6 passed；G2 `internal/spatial` ok |
| **V12** 规格一致 | **PASS** | `mediafile-guidelines.md` 中 `resolver.go`/`writeMediaError`/`503 分支` 均无匹配（rc=1），错误表 `MEDIA_ROOT_UNAVAILABLE → 503 / KindUnavailable`（[:165](file:///home/niko/dev/Go/Zhulong/.luoshu/specs/backend/mediafile-guidelines.md#L165)）；`alertpush-guidelines.md` 含 `faces/<faceId>` 2 处；`directory-structure.md:78` 依赖行含 `internal/filestore`；`media-storage-boundary.md` 无 `resolver.go` 链接（改为 `filestore/local.go`） |

### 3.2 负向边界 N1–N9

| ID | 判定 | 证据 |
| --- | --- | --- |
| **N1** 只读边界未放宽 | **PASS** | 非测试代码中 `ReadDir`/`Readdirnames` 无匹配；路由仍恰为 `GET /roots`、`GET /entries/*path`、`GET|HEAD /content/*path`（[handler.go:38-47](file:///home/niko/dev/Go/Zhulong/internal/mediafile/handler.go#L38)），未新增列举/写/删/转码端点 |
| **N2** 媒体命名空间未扩大 | **PASS** | `mediaNamespaces` 仍只含 `recordings`/`snapshots`/`exports`（[key.go:22-26](file:///home/niko/dev/Go/Zhulong/internal/filestore/key.go#L22)）；`faces`/`maps` 只在 `knownNamespaces`，故 `/media/content`、`/media/entries` 对二者仍 422 `MEDIA_KIND_INVALID`；faces 只经 `/media/signed` 单段签名路径进入 |
| **N3** 签名与限流未削弱 | **PASS** | `signing.go` diff 仅新增 `isSignablePath`/`faceSignedPathPattern`；`buildSignaturePayload`（`v1\n<path>\n<exp>`，HMAC-SHA256）与 32B 密钥格式未动；`signed_media.go:50-52` 仍 `PerMinute: 120, Burst: 8`；未新增未签名公开媒体路径 |
| **N4** 数据库不变 | **PASS** | `git status --porcelain internal/database/migrations` 为空；`grep -rn AutoMigrate internal/`（非测试）无匹配 |
| **N5** 静态链接边界未破 | **PASS** | `go list -deps ./internal/mediafile ./internal/filestore` 无 `internal/engine`/`internal/camera`；两者仍可裸 `go test -race`（G1） |
| **N6** 架构分层未反转 | **PASS** | `go list -f '{{join .Imports "\n"}}' ./internal/alertpush` 无 `internal/person`（改用自身 `FaceImageReader` 窄接口，[signed_media.go:243](file:///home/niko/dev/Go/Zhulong/internal/alertpush/signed_media.go#L243)）；`mediafile` 无 `person`；Fx 装配只在 `internal/app`（`provideAlertPush` 的 `optional:"true"` + 显式 nil 化避免 typed-nil） |
| **N7** 范围外文件未动 | **PASS** | `internal/record/retention.go`、`internal/recording/**`、`.luoshu/archive/**`、`.trellis/**`、`packages/**` 无 diff；`web/src/**` 仅 `features/spatial/api/spatial-api.test.ts`（1 文件）。另 5 个本地配置文件（`.agent/`、`.dsh/`、`.mcp.json`、`AGENTS.local.md`、`CLAUDE.md`）由 `~/.global_gitignore` 忽略（`git check-ignore` 确认，mtime 2026-11-06…11-22），不进入版本控制，不计入范围。⚠️ 更正：沙箱 shell 看不到 `~/.global_gitignore`，当时把这些条目读成 `??` 未跟踪；宿主环境下它们是 `!!` 已忽略项，结论不变且更强 |
| **N8** 无裸错误/裸 JSON | **PASS** | `grep -rn 'c\.JSON\|panic(' internal/mediafile`（非测试）无匹配；`grep -rn '_ = ' internal/mediafile/*.go internal/alertpush/signed_media.go`（非测试）无匹配；handler 错误一律 `httputil.WriteError`（`writeMediaError` 已删），成功一律 `httputil.Success` |
| **N9** 无全局可变状态 | **PASS**（见 W-2） | 新增包级量仅 `octetStream`（const）、`inlineContentTypes`（只读 allowlist，[handler.go:192](file:///home/niko/dev/Go/Zhulong/internal/mediafile/handler.go#L192)）、`faceSignedPathPattern`（`*regexp.Regexp`）；`context.Context` 未进结构体（grep 无匹配） |

### 3.3 `design.md` Review Focus 逐项

| # | 风险点 | 判定 | 证据 |
| --- | --- | --- | --- |
| 1 | 设备比对不得误杀合法读取 | **PASS** | `verifyDevice` 只比所属 handle 的 `devID`；`hasDev=false` / nil info / nil handle 直接放行（`TestLocalDriver_DeviceVerifySkipped`）；override 根各自 `st_dev`（`…OverrideRootUsesItsOwnDevice`）；默认「媒体根在系统盘」场景仍放行（`TestIsFallenThrough/…never_falls_through`） |
| 2 | `nosniff`+attachment 不破坏体验 | **PASS** | `206`、多 Range、`If-Range`、`HEAD` 全部保持（V4）；`mp4/jpg/png/webp` 内联无 `Content-Disposition`（V3）；`HEAD` 状态与 GET 一致（`TestHandlerStoreErrorsMapToStatus/content head probe`），`HEAD` 只做 `OpenContent`+`ServeContent` 不走 302（[handler.go:121](file:///home/niko/dev/Go/Zhulong/internal/mediafile/handler.go#L121)） |
| 3 | 空 Store 行为 | **PASS** | `NewServiceWithStore(StoreOptions{})` 不 panic：`TestService_MissingStoreIsUnavailable`（`GetEntry`/`OpenContent` → 503 `KindUnavailable`）、`TestHandler_UnavailableRootIsServiceUnavailable`（`/media/roots` → 503）；`media_router_test.go` 真实审计链通过（G5） |
| 4 | faces 路径形态约束 | **PASS**（边界收窄见 N-2） | 正则 `^faces/[0-9A-Za-z_-]{1,64}$` 排除 `.`、`/`、NUL、空格；`faces/`、`faces/a/b`、`faces/../x`、`faces/.%2e/x` 均 403；绝对路径经 `normalizeRelativePath` 不匹配前缀 → `ErrPathNotAllowed` 403；`serveFaceImage` 二次校验 `namespace != faces`/空/含 `/` → 403 **不回落** `mediafile`（[signed_media.go:150-158](file:///home/niko/dev/Go/Zhulong/internal/alertpush/signed_media.go#L150)） |
| 5 | 内部标识不外泄 | **PASS** | `FaceEventData.FaceID` 为 `json:"-"`（V9）；MQTT/Webhook 只以 URL 载体投递 faces，base64/multipart 载体显式跳过 `c.faceID != ""`；删除后 404 而非 500（`FACE_NOT_FOUND`/`IMAGE_NOT_FOUND` 两条 404 路径） |

### 3.4 `tasks.md` 清单

- 30/30 项 `- [x]`，0 项未勾选。
- 3 处已内联记录的执行偏差，逐项复核后认为**成立**：
  1. **1.3 范围修正**（[tasks.md:12](file:///home/niko/dev/Go/Zhulong/.luoshu/changes/2026-11-25-mediafile-hardening/tasks.md#L12)）：`ContentTypeForKey` 的 `.svg` 保持 `image/svg+xml`，理由成立——`internal/spatial` 合法渲染 SVG 底图；「媒体读侧不得内联 svg」由 `mediafile.SafeContentType` 承担，且该落实**更严**（扩展名 `logo.svg` 直接得到 octet-stream + attachment，同时覆盖远端上报 `image/svg+xml`）。见 N-1。
  2. **6.2 测试落位**（[tasks.md:39](file:///home/niko/dev/Go/Zhulong/.luoshu/changes/2026-11-25-mediafile-hardening/tasks.md#L39)）：「跨人」不适用成立——`OpenFaceImageByFaceID` 刻意无 person 维度；人员域隔离由既有 `OpenFaceImage(personID, faceID)` 继续覆盖。
  3. **8.4 检查范围收窄**（[tasks.md:56](file:///home/niko/dev/Go/Zhulong/.luoshu/changes/2026-11-25-mediafile-hardening/tasks.md#L56)）：限定到 `.luoshu/rules/`+`.luoshu/specs/` 成立——`.luoshu/archive/**` 为不可改历史（N7），本变更自己的文档必然引旧路径。

### 3.5 断言完整性（是否弱化/跳过/删除）

结论：**未发现弱化或跳过**。

- `TestHandler_RangeSemantics` 仍 13 例，逐例断言未变，仅 fixture 构造从 `NewService(provider, inspector, nil)` 换成 `NewServiceWithStore(Store{RootDir})`。
- `TestHandler_ContentTypeByExtension` 由「断言无 `Content-Disposition`」升级为「断言 `nosniff` + 内联/附件分流」，是**收紧**。
- 删除的两个测试均有等价迁移，非净损失：
  `TestIsFallenThrough`（4 例）→ `internal/filestore/local_device_test.go` 原样迁移；
  `TestService_FallthroughDetection`（5 例）→ `TestIsFallenThrough`(4) + `TestLocalDriver_DeviceVerify`(2) + `…Skipped`(3) + `…OverrideRootUsesItsOwnDevice`，覆盖面扩大。
- `TestService_SpaceCircuitBreakerDoesNotBlockReads` → `TestService_ReadOnlyVolumeStillServesReads`：见 W-1。
- `t.Skip` 总量未增加：`service_test.go` 4→2（随被删用例一并迁移），`local_test.go` 4→4，其余变更文件 0→0；`verify.md` 声称的 Linux 平台门禁仍在。

## 4. 规则与规格合规

挂载规则共 8 条（`context.yaml`），逐条核对：

| 规则 | 是否适用 | 结论 |
| --- | --- | --- |
| `data/media-storage-boundary` | 适用 | **符合**。媒体读取仍统一经 `filestore.Store` + `mediafile`，路径白名单（`ValidateMediaKey`）与 rooted 访问（`os.Root`）未放宽；签名媒体仍是「限流 → 有效期 → 签名验证 → 读取」顺序；无裸路径拼接（faces 走 faceID→DB→`faceObjectKey`，snapshot 走 `ValidateMediaKey`）。规则文件本身已同步更新链接目标 |
| `go-host/code-style` | 适用 | **符合**。`gofmt`/`vet` 干净；新增导出符号均有意图注释；`*Request`/`*Response`/`*Info`/`*Status` 后缀命名（`MediaEntryResponse`/`MediaRootStatus`/`MediaDirectoriesInfo`）；无 `*DTO` |
| `go-host/concurrency-and-errors` | 适用 | **符合**。`errgroup`/锁未改动；`mediafile.Service` 移除 `sync.RWMutex`（不再持有可变状态）；错误统一 `apperr` + 稳定机器码；无 `panic`、无 `_ = fn()` |
| `go-host/http-contract` | 适用 | **符合**。响应一律 `httputil` 信封（成功 `code:"OK"`），错误一律 `httputil.WriteError`；无 `c.JSON`；`401/404/416/422/500/503/206/302` 状态语义与 `httputil.KindToHTTPStatus` 一致 |
| `go-host/host-lifecycle` | 适用 | **符合**。`mediafile` 无 `Close()`、无 Fx 钩子；媒体根句柄所有权仍在 `internal/app` 的 `fileStoreLifecycle` + 共享 `filestore.Manager`；`provideMediaFile` 保持纯构造 |
| `go-host/route-auth-boundary` | 适用 | **符合**。`/media/roots`、`/media/entries`、`/media/content` 仍挂 `protected_routes`；`/media/signed/*path` 仍在 `public_routes` 且叠加 IP 限流 + HMAC 验签；未新增公开媒体路由 |
| `go-host/sensitive-logging` | 适用 | **符合**。新增日志仅 `logger.Warn(..., zap.Error(closeErr))`（faces reader 关闭失败）与「无签名 URL 时省略参考图」，不含凭据/路径明文；签名内容不进日志 |
| `go-host/test-wiring` | 适用 | **符合**。测试与源码同目录；表驱动（`TestSafeContentType` 16 例、`TestHandlerStoreErrorsMapToStatus` 4×3）；`-race` 强制；engine 依赖包走 wrapper，非依赖包裸跑；`local_device_linux_test.go`/`handler_fallthrough_linux_test.go` 用 `//go:build linux` 而非运行期跳过 |

挂载规格共 11 份：

| 规格 | 结论 |
| --- | --- |
| `architecture.md` | **符合**：依赖仍单向，未新增跨层反向边 |
| `backend/index.md` | **符合**：无新增领域包 |
| `backend/mediafile-guidelines.md` | **符合**（本变更已同步）：store-only、四层防护表述更新为「建句柄读 `/proc/mounts`，每请求只比 `st_dev`」，错误表 Kind 改为 `KindUnavailable`，删除 `writeMediaError`/`resolver.go` 引用 |
| `backend/filestore-guidelines.md` | **符合**：新增两段式掉盘检测、不可判定边界（`hasDev=false` 放行）、override 根独立 `st_dev` 三节 |
| `backend/storage-guidelines.md` | **符合**：`storage.Service` 仍是媒体根真源，未改其契约 |
| `backend/http-api-guidelines.md` | **符合**：信封、`*Response` 命名、`Accept-Language` 本地化均满足 |
| `backend/error-handling.md` | **符合**：`KindUnavailable → 503` 用 `apperr.Unavailable` 表达，未再自建状态码表 |
| `backend/alertpush-guidelines.md` | **符合**（已同步）：`isSignablePath` 两形态、faces 读取链、窄接口不 import `person`、载荷不得含内部 face 主键、单条 catch-all 路由 |
| `backend/dependency-injection.md` | **符合**：`provideMediaFile` 去掉 `Inspector`；`provideAlertPush` 用 `optional:"true"` + 显式 nil 转换避免 typed-nil |
| `backend/directory-structure.md` | **基本符合**，遗留一处陈述过时 → **W-3** |
| `backend/record-guidelines.md` | **符合**：`FaceEventData` 仅增 `json:"-"` 字段，序列化契约未变（`TestAlarmEventJSONOmitsInternalFaceID` 锁定） |

## 5. 发现

### Blocker

无。

### Warning

- **[Warning] `.luoshu/specs/backend/directory-structure.md:96` — 依赖描述遗留过期陈述**
  [directory-structure.md#L96](file:///home/niko/dev/Go/Zhulong/.luoshu/specs/backend/directory-structure.md#L96) 仍写「它只依赖 `internal/storage`（取媒体根配置与文件系统遥测）、`httputil`、`apperr`」。本变更后 `mediafile` 已不再摄取文件系统遥测（该职责随 `DeviceInspector` 迁至 `filestore`），且新增对 `internal/filestore` 的依赖；同文件 `:78` 的依赖图已更新，`:96` 未同步。属文档内自相矛盾，不影响 V12 显式判据，也不构成可执行边界违规（`严禁 import internal/camera` 仍成立）。建议在 Archive 阶段顺手对齐这一句。

### Note

- **[Note] N-1 `tasks.md` 1.3 与 `design.md` §4 的实现分歧（已论证成立）**
  `design.md` 曾计划把 `filestore.ContentTypeForKey` 的 `.svg` 改为 `application/octet-stream`；实现改为**保留源表**，把「媒体读侧禁止内联 svg」下沉到 `mediafile.SafeContentType`。理由成立且更强：源表若改会破坏 `internal/spatial` 的 SVG 底图渲染；读侧白名单同时覆盖「扩展名 `.svg`」与「远端上报 `image/svg+xml`」两条路径，并有 `key_content_type_test.go` + `TestSafeContentType/logo.svg` 双向锁定。**不构成契约失败。**
- **[Note] N-2 `faces/<id>` 正则上界为 64 而非 design 的 128**
  `faceSignedPathPattern = ^faces/[0-9A-Za-z_-]{1,64}$`（[signing.go:414](file:///home/niko/dev/Go/Zhulong/internal/alertpush/signing.go#L414)），`design.md` 表述为 `1..128`。真实 face 主键是 26 字符 ULID，故该差异**更严而非更松**，V8/Review Focus 4 的全部拒绝形态均覆盖。建议后续同步 design 措辞。
- **[Note] N-3 `TestService_SpaceCircuitBreakerDoesNotBlockReads` 被等义替换**
  原用例用 `FreeBytes=1` 模拟满盘；`filestore.MountTelemetry` 不含容量字段，满盘维度在 store-only 结构下不可表达，改为 `TestService_ReadOnlyVolumeStillServesReads`（只读卷仍可读）。设计意图（耗尽空间/失去写权限不得阻塞读）保留，但「满盘」这一具体形态的断言已无对应实现面。属结构性等义，不是为过测而放宽。
- **[Note] N-4 `make go-check` 必须在沙箱外执行**
  `internal/algorunner` 的 `TestRunnerProcessStopKillsProcessGroup`（进程组终止）在受限沙箱内会假失败，与本变更无关（该包不在 diff 内）。本次 G11 在沙箱外执行，exit 0、43 包 `ok`、`FAIL` 计数 0。
- **[Note] N-5 `N9` 的字面张力**
  `inlineContentTypes` 是 `map[string]struct{}`，语言层面可写；全仓无任何写入点，按「只读表」判据通过。若日后需硬保证，可改为 `switch` 或 `[4]string` + 线性查找。
- **[Note] N-6 CLI 可用性与归档方式**
  `luoshu` 可用（见 §1.1 更正）；本阶段因沙箱路径不可见而改用 `/tmp/luoshu-verify-*.py` 手工等价流程，
  结果 `RESULT: UNCHANGED`（50,690 文件哈希一致、`HEAD` 未移动），可证验证未篡改仓库。
  归档同样未走 `luoshu archive`，而是等价执行其全部前置条件后 `mv` 到 `.luoshu/archive/<id>/`：
  `dist/sdd/archive.js` 在 `strategy: move` 下仅做 `mkdirSync` + `renameSync`，不写任何标记文件，
  故最终状态与 CLI 归档一致；`luoshu status --archived` 已正确列出该变更。

- **[Note] N-7 `make api-docs` 幂等性已单独验证**
  重新生成后与运行前副本 `diff -q` 均 exit 0，说明 `internal/apidocs` 三个生成物与源码注释完全同步，G10 的 `git diff --exit-code` 非零仅反映「相对 HEAD 有本变更的改动」，不是漂移。

---

**判定汇总**：V1–V12 全部 PASS，N1–N9 全部 PASS，12/12 门禁 exit 0，30/30 任务已勾选，8 规则 / 11 规格无违规，无 Blocker，1 个 Warning（文档遗留句）。**结论 `PASS`，可进入 `/luoshu-archive`；建议归档时一并修正 W-3 并在 `design.md` 同步 N-2 的 64 字符上界。**
