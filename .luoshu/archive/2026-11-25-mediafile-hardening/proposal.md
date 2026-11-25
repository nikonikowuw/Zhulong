# 媒体读取层加固与告警参考图投递修复

来源：2026-11-25 对 `internal/mediafile` 的只读 Explore（`.luoshu` 规格、规则、活动变更、全仓调用点与 `go test -race` 实测）。本变更把 Explore 结论中「真实缺陷、死代码、契约漂移」一次性收敛。

## 背景与问题

`internal/mediafile` 的只读边界与路径防护本身成立（`filestore.ValidateMediaKey` + `os.Root` + 命名空间白名单，41 个单测全过），但 Explore 发现以下问题：

1. **响应头可致脚本执行**：`handler.go:159-163` 在 `contentTypeForPath` 返回 `application/octet-stream` 时盲信 `info.ContentType`，且从不设置 `X-Content-Type-Options: nosniff`、不设 `Content-Disposition`。`.svg` 经 `filestore.ContentTypeForKey`（`internal/filestore/key.go:145-146`）映射为 `image/svg+xml`，S3 后端还直接信任远端 `Content-Type`（`internal/filestore/s3.go:406-416`），可被浏览器内联执行。
2. **告警参考图永远投递不到**：`person_faces.image_path` 存 `facesDir` 下的裸文件名（`internal/person/service.go:941-953`），经 `recognitions.gallery_image_path`（`internal/record/service_build.go:78`）进入 `alertpush` 的 `ImageRoleReference`（`internal/alertpush/images.go:44-46`），随后被 `URLSigner.Sign` 的 `snapshots/` 前缀检查（`internal/alertpush/signing.go:90`）与 `ValidateMediaKey` 的媒体命名空间白名单双双拒绝，参考图被静默丢弃；单测用 `snapshots/gallery/p1.jpg` 掩盖了真实数据形态。
3. **掉盘检测只发生在句柄建立时**：`filestore/local.go:674-706` 把 `selfDev` 算完即丢弃（`localRootHandle` 只有 `path`/`root`），运行期外置盘卸载后 `Open`/`Stat` 不再复查，会把系统盘内容当成媒体返回。
4. **`MEDIA_ROOT_UNAVAILABLE` 用错 Kind**：`service.go:270-278` 与 `internal/filestore/{local,manager,s3,memory,types}.go` 共 13 处返回 `apperr.Internal`，而 `apperr.KindUnavailable`（`internal/apperr/error.go:196-203`）与 `httputil.KindToHTTPStatus`（`internal/httputil/errors.go:97-98`）早已支持 503；`handler.go:66-88` 的 `writeMediaError` 成了过期补丁，注释与规格（`mediafile-guidelines.md:151,159`）都在描述一个已不存在的缺口。
5. **legacy provider 路径是死代码且带并发/生命周期缺陷**：`NewService` / `NewMediaFileComponents` 仅测试调用，生产一律 `Store` 注入；该路径懒建 `*filestore.Manager` 且永不关闭，`resolveStore` 在 `s.mu` 外读 `MediaRoot`（`service.go:273`）可与热切换交错回写旧根。`resolver.go` 与其 `device_unix.go`/`device_other.go` 已无任何生产调用方，全部逻辑在 `filestore` 有第二份。
6. **契约漂移**：顶层载荷 `MediaEntry`/`MediaRootInfo` 与嵌套 `MediaDirectories` 不符合 `*Response`/`*Status`/`*Info` 命名；Swagger 漏 `HEAD`、302、500、401；`PRESIGN_UNSUPPORTED` 无本地化单测；`spatial` 的 Go/前端测试仍用会被 422 拒绝的 `crops/`、`faces/` fixture。

## Goal

- 媒体响应只以「白名单内联 MIME」返回，其余强制不可嗅探 + 附件下载。
- 告警参考图可通过「人脸 ID 签名路由」真实投递，且不把 `faces/` 暴露成路径可寻址的媒体命名空间。
- 掉盘检测覆盖运行期卸载，错误统一为 503 `KindUnavailable`。
- 删除 legacy provider 路径与 `resolver.go` 死代码，`mediafile` 收敛为 store-only。
- 规格、规则、Swagger、测试与实现一致。

## In Scope

- `internal/filestore/local.go`：`localRootHandle` 记录根 `st_dev`，`Open`/`Stat` 每次比对；`deviceIDOf` 返回 `hasDev`。
- `internal/filestore/key.go`：`ContentTypeForKey` 不再为 `.svg` 产出活动 MIME。
- `internal/filestore/*`、`internal/mediafile`：`MEDIA_ROOT_UNAVAILABLE` 统一 `apperr.Unavailable`。
- `internal/mediafile`：删除 `resolver.go`、`device_unix.go`、`device_other.go`、`resolver_test.go`；删除 `DeviceInspector` 契约与适配器、`NewService`、`NewMediaFileComponents`、`resolveStore` 的 provider 分支与 `syncLocalManager`。
- `internal/mediafile/handler.go`：新增导出 `SafeContentType`；`ServeContent` 设置 `nosniff` 与非内联 `Content-Disposition`；删除 `writeMediaError`。
- `internal/mediafile/model.go`：`MediaEntry`→`MediaEntryResponse`、`MediaRootInfo`→`MediaRootStatus`、`MediaDirectories`→`MediaDirectoriesInfo`。
- `internal/record`：`FaceEventData.FaceID`（`json:"-"`）由 `MatchedFaceID` 填充。
- `internal/person`：新增 `OpenFaceImageByFaceID(ctx, faceID)`（复用 `faceObjectKey` 与 `mapFaceOpenError`）。
- `internal/alertpush`：`SignedMediaHandler` 在既有 `/media/signed/*path` 内分派 `faces/<faceID>`；签名器允许 `snapshots/` 与单段 `faces/`；参考图候选改用 face ID 生成 URL；按扩展名给出 MIME。
- `internal/app`：`provideMediaFile` / `provideAlertPush` 参数与构造调用同步。
- Swagger 注解、`internal/apidocs` 重新生成、对应单测与 `.luoshu` 规格/规则同步。
- `internal/spatial` 与 `web/src/features/spatial` 的测试 fixture 修正。

## Out of Scope

- 不新增媒体写入、删除、目录列举、转码或缩略图能力；`mediafile` 仍是 O(1) 只读字节层。
- 不修改 `ValidateMediaKey` 的媒体命名空间白名单（`recordings`/`snapshots`/`exports`），不把 `faces/` 暴露到 `/media/content` 或 `/media/entries`。
- 不修改 HMAC 算法、密钥长度（32B）与签名载荷格式；不新增未签名公开路径；不改既有 120 req/min + burst 8 限流参数。
- 不新增或修改数据库 schema/迁移，不回填历史 `gallery_image_path`（历史记录不重推；无 `FaceID` 时按既有行为省略参考图）。
- 不改前端业务渲染逻辑（仅修正 `spatial` 的前端测试 fixture）。
- 不修改 `.luoshu/archive/**` 中的历史验证报告（行号已随代码漂移，按归档策略保持原样）。
- 不改 `record`/`recording` 使用 `mediafile.NewMediaRootProvider` 的语义。
- 不引入 `internal/engine` / `internal/camera` 依赖（保持可裸跑 `go test -race`）。

## 影响范围

模块：`internal/mediafile`、`internal/filestore`、`internal/alertpush`、`internal/person`、`internal/record`、`internal/app`、`internal/spatial`（仅测试）、`internal/apidocs`（生成物）、`web/src/features/spatial`（仅测试）、`.luoshu/specs/backend/*`、`.luoshu/rules/data/media-storage-boundary.md`。

对外契约变化：
- 媒体响应新增 `X-Content-Type-Options: nosniff`；非内联类型新增 `Content-Disposition: attachment`；未知/SVG 不再内联。
- `MEDIA_ROOT_UNAVAILABLE` 的 HTTP 状态恒为 503（此前依赖 handler 补丁，现由 `KindUnavailable` 决定）。
- `/api/v1/media/signed/faces/<faceId>` 成为参考图投递形态（同一路由的 `faces/` 前缀分支）；`snapshots/` 行为不变。
- Swagger definition 名随类型改名而变（`mediafile.MediaEntryResponse` 等）。

活动变更无重叠：`2026-11-12-stranger-cluster-trajectory` 仅通过 `SnapshotFileChecker → mediafile.Service.GetEntry` 间接读取，`2026-11-15-face-track-fusion-identity` 仅限 `packages/face_recognition`。
