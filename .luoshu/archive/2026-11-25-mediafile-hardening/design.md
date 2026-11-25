# Design: 2026-11-25-mediafile-hardening

## 0. 前置事实（Explore 实测）

- `internal/mediafile` 与 `internal/filestore` 均不依赖 `internal/engine` / `internal/camera`，`go list -deps` 干净，可裸跑 `go test -race`。
- 当前基线：`go test -race -v ./internal/mediafile/...` 41/41 顶层、78/78 子测试通过；`go vet` 干净。
- 生产装配唯一入口：`internal/app/app.go:507-520`（`provideMediaFile`，`Store` 即共享 `*filestore.Manager`）与 `internal/app/app.go:1165-1199`（`provideAlertPush`）。
- `NewService` / `NewMediaFileComponents` 仅被 `internal/mediafile/{handler,service}_test.go` 与 `internal/app/media_router_test.go:96-100` 调用。

## 1. `filestore`：运行期掉盘检测

现状（`internal/filestore/local.go:674-706`）：`openVerifiedRoot` 由 `deviceIDOf(root)` 得到 `selfDev`，只用于一次 `verifyNotFallenThrough`，随后被丢弃；`localRootHandle{path, root}` 不保留设备号，`Open`（`:324-369`）与 `Stat`（`:371-402`）不再复查。运行期卸载后 `openat` 落到父文件系统，`st_dev` 变化但无人比对。

设计：

```go
type localRootHandle struct {
	path   string
	root   *os.Root
	devID  uint64
	hasDev bool
}

func deviceIDOf(root *os.Root) (dev uint64, hasDev bool, err error) // 由 (uint64, error) 扩展

func (h *localRootHandle) verifyDevice(info fs.FileInfo) error {
	if h == nil || !h.hasDev {
		return nil
	}
	dev, ok := deviceIDFromFileInfo(info)
	if !ok || dev == h.devID {
		return nil
	}
	return apperr.Unavailable(
		"MEDIA_ROOT_UNAVAILABLE",
		"Media root device changed",
		ErrStoreUnavailable,
	)
}
```

- `openVerifiedRoot` 把 `selfDev/hasDev` 写入 handle（同一 root 的 `selfDev` 就是该命名空间根的设备）。
- `LocalDriver.Open` 在 `file.Stat()` 之后、`IsDir` 判定之前调用 `handle.verifyDevice(info)`，失配则 `closeReaderBestEffort(file)` 并返回错误。
- `LocalDriver.Stat` 在 `handle.root.Stat` 成功后同样调用。
- `verifyNotFallenThrough` 的构造期检查保留（覆盖「打开句柄前已卸载但挂载点仍存在」的场景）。构造前就已是空挂载点（`selfDev == rootDev`）无法用设备号区分，属已知不可判定边界，在规格中写明，不新增配置期望项。
- `deviceIDFromFileInfo` / `isFallenThrough` 的跨平台语义保持不变（Unix 读 `Stat_t.Dev`，非 Unix 返回 `ok=false`，`verifyDevice` 因此跳过）。
- 该检查只比对同一 handle 下的文件，`faces`/`maps` 命名空间各有自己的根与设备号，不会误杀。

## 2. `mediafile`：收敛为 store-only

删除：

| 文件/符号 | 理由 |
| --- | --- |
| `internal/mediafile/resolver.go`（`newResolver`/`resolver`/`validate`/`mediaRootKind`/`mediaPathSegment`/`mapOpenError`） | 生产零调用方，逻辑已在 `internal/filestore/key.go:55-106` 与 `local.go` 实现 |
| `internal/mediafile/device_unix.go`、`device_other.go`、`resolver_test.go` | 随 resolver 一并删除；`deviceIDFromFileInfo`/`isFallenThrough` 由 `filestore` 保留一份 |
| `contract.go` 的 `DeviceInspector` | 删除后 `NewDeviceInspector`、`storageDeviceInspector`、`deviceInspectorMountAdapter` 一并删除（共享 `filestore.Manager` 已由 `provideStorage` 注入 `filestoreMountInspectorAdapter`） |
| `module.go` 的 `NewMediaFileComponents`、`service.go` 的 `NewService` | legacy provider 路径，仅测试使用 |
| `StoreOptions.Provider` / `.Inspector`、`Service.{provider,inspector,mu,rootPath,localMgr}`、`resolveStore` 的懒建分支、`syncLocalManager` | 生产 `Store` 恒非 nil；删除后顺带消除 `s.mu` 外读 `MediaRoot` 的竞态与无人关闭的本地 Manager |

保留：

- `contract.go` 的 `MediaRootProvider`（`record`/`recording` 仍用 `NewMediaRootProvider`）与 `DeliveryModeProvider`。
- `provider.go` 的 `NewMediaRootProvider`、`NewDeliveryModeProvider`；两者补 `nil` 守卫（`p == nil || p.service == nil`）。
- `telemetry_linux.go` / `telemetry_nonlinux.go` 的 `deviceTelemetryIsReal`（`GetRootInfo` 仍在用）。

新的解析语义（`service.go`）：

```go
func (s *Service) resolveStore(ctx context.Context) (filestore.Store, error) {
	if s.store == nil {
		return nil, apperr.Unavailable(
			"MEDIA_ROOT_UNAVAILABLE",
			"Media store is not configured",
			filestore.ErrStoreUnavailable,
		)
	}
	return s.store, nil
}
```

构造函数保持「纯」：`NewServiceWithStore` 只做字段赋值与默认值填充；`Store` 为 nil 时不 panic，由请求期返回 503。

装配调整：

```go
// internal/app/app.go
type mediaFileParams struct {
	fx.In
	StorageSvc *storage.Service
	FileStore  *filestore.Manager
	Logger     *zap.Logger
}

comp := mediafile.NewMediaFileComponentsWithStore(mediafile.StoreOptions{
	Store:        p.FileStore,
	DeliveryMode: mediafile.NewDeliveryModeProvider(p.StorageSvc),
	Logger:       p.Logger,
})
```

`internal/app/media_router_test.go` 改用 `NewMediaFileComponentsWithStore` + `filestore.NewLocalDriver(filestore.LocalConfig{RootDir: mediaRoot})`（`audithttp` 真实中间件与 `auditSvc.Stop(ctx)` 保持不变）。

## 3. 错误 Kind：`MEDIA_ROOT_UNAVAILABLE` → `KindUnavailable`

改动点（全部 `apperr.Internal("MEDIA_ROOT_UNAVAILABLE", ...)` → `apperr.Unavailable(...)`，code 与文案不变）：

- `internal/mediafile/service.go`（收敛后仅 `resolveStore` 一处）。
- `internal/filestore/local.go:615,621,632,640,674-706,737-750`、`manager.go:241,608`、`s3.go:442`、`memory.go:100,200,267`、`types.go:158`。

`internal/httputil/errors.go:97-98` 已把 `KindUnavailable` 映射为 503，因此：

- 删除 `handler.go:66-88` 的 `writeMediaError`，三个 handler 直接 `httputil.WriteError(c, err)`；同步删除不再使用的 `errors`/`apperr` 导入。
- `internal/person/service.go:1218-1226` 的 `mapFaceOpenError` 仍按 `appErr.Code` 匹配 `"MEDIA_ROOT_UNAVAILABLE"`，不受 Kind 变化影响（仍映射为 `STORAGE_ERROR` 500/业务语义）。

风险控制：`MEDIA_ROOT_UNAVAILABLE` 的所有消费者都以 code 为准（已用 `grep -rn "MEDIA_ROOT_UNAVAILABLE"` 全量确认），无按 Kind 分支的逻辑。

## 4. 响应头安全：统一内容类型判定

在 `internal/mediafile/handler.go` 新增导出 helper（`alertpush` 复用，避免两份白名单）：

```go
// SafeContentType 返回确定的 Content-Type 与是否允许内联预览。
func SafeContentType(name, provided string) (contentType string, inline bool)

var inlineContentTypes = map[string]bool{
	"video/mp4":  true,
	"image/jpeg": true,
	"image/png":  true,
	"image/webp": true,
}
```

规则：

1. 先按扩展名（`.mp4` / `.jpg` / `.jpeg` / `.png` / `.webp`）判定，命中即内联。
2. 未命中时，把 `provided`（即 `ObjectInfo.ContentType`，仅 S3 可能非空）去参数（`;` 之后）、`TrimSpace`、`ToLower`，**仅当结果在白名单内**才内联；否则一律 `application/octet-stream`。
3. `ServeContent` 无条件设置 `X-Content-Type-Options: nosniff`。
4. `inline == false` 时设置 `Content-Disposition: attachment`，文件名用 `mime.FormatMediaType("attachment", map[string]string{"filename": info.Name})` 生成（键已由 `ValidateMediaKey` 限制为 `[A-Za-z0-9_.-]`，不存在头注入）。
5. 白名单内类型保持无 `Content-Disposition`（内联预览是端点目的），Range/206 逻辑不变。

配套：`filestore.ContentTypeForKey` 的 `.svg` 分支改为 `application/octet-stream`，避免写入端把活动类型带进 S3 元数据（`redirect` 模式的服务端签名 URL 指向 operator 配置的 S3 origin，改元数据是唯一能在源头收敛的手段）。`.webp` 保持 `image/webp`。

## 5. 命名与 Swagger

按 `http-api-guidelines.md`「命名约定」表：

| 现名 | 新名 | 位置 |
| --- | --- | --- |
| `MediaEntry` | `MediaEntryResponse` | `GET /media/entries/*path` 顶层 `data` |
| `MediaRootInfo` | `MediaRootStatus` | `GET /media/roots` 顶层 `data`（GET 状态载荷） |
| `MediaDirectories` | `MediaDirectoriesInfo` | `MediaRootStatus.Directories` 嵌套投影 |

`entryFromObjectInfo` 的返回类型同步改名；Swagger `@Success` 的 `{data=...}` 同步为 `MediaEntryResponse` / `MediaRootStatus`。

注解补齐（`handler.go`）：

- `GetContent`：追加 `@Router /media/content/{path} [head]`、`@Success 302 {string} string "Redirect to presigned URL"`、`@Failure 500 {object} httputil.Response`。
- `GetRoots` / `GetEntry`：追加 `@Failure 401 {object} httputil.Response`（均挂在 `auth.RequireAuth` 之后）。
- `internal/apidocs` 由 `make api-docs` 重新生成，不手改。

## 6. 告警参考图：face-ID 签名投递

### 6.1 数据侧（`internal/record`）

```go
type FaceEventData struct {
	...
	GalleryImagePath string `json:"gallery_image_path,omitempty"`
	// FaceID 仅用于服务端生成签名 URL，不得进入任何序列化载荷。
	FaceID string `json:"-"`
}
```

`internal/record/service.go:934-943` 的 `eventFromRecognition` 填充 `FaceID: rec.MatchedFaceID`。`GalleryImagePath` 保留（前端/历史语义不变），但不再作为投递依据。

### 6.2 读取侧（`internal/person`）

```go
// OpenFaceImageByFaceID 按人脸 ID 打开底库图片，供服务端签名投递使用。
func (s *Service) OpenFaceImageByFaceID(
	ctx context.Context,
	faceID string,
) (filestore.ReadSeekCloser, filestore.ObjectInfo, error)
```

实现：`s.store.GetFace(ctx, faceID)` → `s.faceObjectKey(face.ImagePath)` → `s.fileStore.Open(ctx, key)`；错误经既有 `faceLookupError` / `mapFaceOpenError` 映射（人脸不存在 → 404 `FACE_NOT_FOUND`，文件缺失 → 404 `IMAGE_NOT_FOUND`，根不可用 → `STORAGE_ERROR`）。不新增路径输入，`faces/` 仍不可被路径寻址。

### 6.3 签名与分派（`internal/alertpush`）

- `URLSigner.Sign` / `Verify`（`signing.go:86-146`）的前缀检查改为：

```go
func isSignablePath(normPath string) bool {
	if strings.HasPrefix(normPath, "snapshots/") {
		return true
	}
	rest, ok := strings.CutPrefix(normPath, "faces/")
	return ok && rest != "" && !strings.Contains(rest, "/") && validFaceID(rest)
}
```

`validFaceID` 复用与 `filestore` 段规则一致的 `^[A-Za-z0-9_.-]{1,128}$`（在 `alertpush` 内以包级 `regexp` 声明，避免导出 `filestore` 内部实现细节）。`snapshots/` 判定与错误码（`ErrPathNotAllowed`）保持不变。

- `SignedMediaHandler`（`signed_media.go`）新增依赖与分支：

```go
type FaceImageReader interface {
	OpenFaceImageByFaceID(
		ctx context.Context,
		faceID string,
	) (filestore.ReadSeekCloser, filestore.ObjectInfo, error)
}
```

`ServeSignedMedia` 在 `Verify` 成功后按 `filestore.SplitKey(relPath)` 分派：

- `snapshots` → 现有 `h.mediaHandler.ServeContent(c, relPath)`，行为不变。
- `faces` → `h.serveFaceContent(c, rest)`：校验单段 faceID，调用 `faceReader.OpenFaceImageByFaceID`，按 `mediafile.SafeContentType(info.Name, info.ContentType)` 写头（`nosniff` + 非内联 attachment），再 `http.ServeContent`。
- 其他命名空间（`recordings`/`exports`/`maps`）→ 403 `PATH_NOT_ALLOWED`（签名器已拒绝，此处为防御性兜底）。

路由不新增：Gin 的 `/signed/*path` 是 catch-all，不能再挂静态兄弟路由（会 panic 冲突），因此 `faces/` 分支必须留在同一 handler 内。限流（`httpmiddleware.RateLimit`，120/min + burst 8）对两者一致。

### 6.4 生成侧（`internal/alertpush/images.go`）

```go
type imageCandidate struct {
	role    string
	relPath string
	faceID  string
}
```

- 参考图候选：`faceID: ev.Face.FaceID`，`relPath` 仅作无签名器时的兼容回退。
- `mintImageURL` 优先级：`faceID != ""` 且 signer 可用 → `generateSignedURL(base, signer, "faces/"+faceID, ttl)`（`sizeBytes` 留 nil，避免为读尺寸多开一次底库文件）；否则沿用 `PresignMediaURL` → `generateSignedURL(relPath)` 旧路径。
- MIME：`newImageInfo` 不再硬编码 `image/jpeg`，改为按文件名扩展名映射（jpeg/png/webp），未知回退 jpeg。

### 6.5 装配（`internal/app`）

- `alertpush.Options` 增加 `FaceImages FaceImageReader`；`NewSignedMediaHandler(signer, mediaHandler, faceReader, logger)`。
- `alertPushParams` 增加 `PersonService *person.Service`，`provideAlertPush` 传入 `p.PersonService`。`alertpush` 只依赖自己定义的窄接口，不 import `internal/person`，层图仍为 `alertpush ➔ {mediafile, record, ...}`。
- `provideMediaFile` 按 §2 精简。

## 7. 测试与文档

- `internal/mediafile`：fixture 改为 `NewLocalDriver(LocalConfig{RootDir: t.TempDir()})` 注入；删除 provider 专属用例（热切换、provider 掉盘），等价覆盖移交 `filestore`。
- 新增 `internal/filestore/local_device_test.go`：合成 `fs.FileInfo`（`Sys()` 返回 `*syscall.Stat_t{Dev: …}`）验证同设备放行、异设备 503；迁移 `TestIsFallenThrough` 到 `filestore`。
- 新增 MIME 用例：`.svg` 文件名、远端 `text/html`、远端 `image/png; charset=binary`、未知扩展名。
- 新增 faces 签名用例：合法、过期、篡改、`faces/../x`、`faces/a/b`、空 faceID、人脸不存在、限流 429。
- 补 `PRESIGN_UNSUPPORTED` 本地化断言、`ExistsInSpool=true` 不 302。
- `internal/spatial/service_test.go:228,297` 与 `web/src/features/spatial/api/spatial-api.test.ts:112` 的 `crops/`、`faces/` 改为 `snapshots/...`。
- 规格更新：`mediafile-guidelines.md`（错误表 Kind、MIME/nosniff/attachment、删除 resolver 引用、命名、store-only 依赖）、`alertpush-guidelines.md`（faces 签名分支与参考图）、`filestore-guidelines.md`（运行期设备比对）、`directory-structure.md:78`（补 `internal/filestore`）、`.luoshu/rules/data/media-storage-boundary.md:17`（链接改 `internal/filestore/local.go`）。

## Technical Research & References

无新增或升级第三方依赖，全部使用仓库既有能力与 Go 标准库：

- `os.Root`（Go 1.24+，本仓库 `go 1.27.1`）：<https://pkg.go.dev/os#Root> —— `Open`/`Stat` 均相对目录句柄解析，拒绝逃逸符号链接；`local.go` 已在使用。
- `http.ServeContent`（Range/206/416 语义）：<https://pkg.go.dev/net/http#ServeContent> —— 现有 13 例 RFC 7233 测试即以其行为为准。
- `mime.FormatMediaType`：<https://pkg.go.dev/mime#FormatMediaType> —— 生成 `Content-Disposition` 参数，避免手拼引号。
- `X-Content-Type-Options`：<https://developer.mozilla.org/docs/Web/HTTP/Headers/X-Content-Type-Options> —— `nosniff` 阻止 MIME 嗅探。
- 仓库内权威规格：`.luoshu/specs/backend/mediafile-guidelines.md`、`filestore-guidelines.md`、`alertpush-guidelines.md`、`http-api-guidelines.md`（命名表）、`error-handling.md`（`locale.go` 注册约定）。
- Gin catch-all 与静态兄弟路由冲突：`gin` 基于 httprouter，`/signed/*path` 下不可再注册 `/signed/faces/:id`（启动 panic），故采用同 handler 前缀分派。参见 `internal/app/router.go:83-146` 的既有路由组织方式。

## Review Focus

1. **设备比对不得误杀合法读取**：同一 root handle 下的文件 `st_dev` 恒等于根 `st_dev`；`faces`/`maps` 使用各自 override 根，比较必须基于所属 handle 而非「媒体根」。非 Unix 平台 `deviceIDFromFileInfo` 返回 `ok=false`，必须直接放行。
2. **`nosniff` + attachment 不破坏既有媒体体验**：MP4 拖拽播放（206）、`<img>` 内联预览、`HEAD` 探测大小必须保持；只有白名单外类型才附件化。
3. **移除 legacy 路径后的空 Store 行为**：`NewServiceWithStore(StoreOptions{})` 不得 panic，任何读取端点返回 503 `MEDIA_ROOT_UNAVAILABLE`；`media_router_test.go` 的真实审计链路必须仍然通过。
4. **faces 签名路径的形态约束**：只接受 `faces/<单段 1..128 合规字符>`；`faces/../x`、`faces/a/b`、NUL、绝对路径、URL 编码绕过都必须 403，且不得回落到 `mediafile`（否则 `ValidateMediaKey` 会给出 422，暴露内部命名空间差异）。
5. **内部标识不外泄**：`record.FaceEventData.FaceID` 必须 `json:"-"`，任何 MQTT/Webhook/HTTP 载荷都不得出现内部 face 主键；人脸被删除后签名 URL 必须 404 而非 500。
