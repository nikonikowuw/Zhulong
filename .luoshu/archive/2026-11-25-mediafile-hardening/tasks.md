# Tasks: 2026-11-25-mediafile-hardening

> 依赖自底向上，严禁前向依赖。`mediafile` / `filestore` / `person` / `spatial` 不依赖 `internal/engine`，可裸跑 `go test`；`record` / `alertpush` / `app` 依赖 engine，必须走 `python3 native/scripts/build.py go …`。

## 1. Filestore 运行期掉盘检测

- [x] 1.1 (deps: none) 在 `internal/filestore/local.go` 给 `localRootHandle` 增加 `devID`/`hasDev`，把 `deviceIDOf` 改为返回 `(uint64, bool, error)`，新增 `(*localRootHandle).verifyDevice(fs.FileInfo) error`（失配返回 `apperr.Unavailable("MEDIA_ROOT_UNAVAILABLE", "Media root device changed", ErrStoreUnavailable)`），并在 `Open`（`file.Stat()` 之后、`IsDir` 之前）与 `Stat`（`handle.root.Stat` 之后）调用（check: `go test -race ./internal/filestore`）。
- [x] 1.2 (deps: 1.1) 新增 `internal/filestore/local_device_test.go`：用合成 `fs.FileInfo`（`Sys()` 返回 `*syscall.Stat_t{Dev: …}`）覆盖同设备放行、异设备 503、`hasDev=false` 放行，并把 `TestIsFallenThrough` 从 `internal/mediafile/service_test.go` 迁移到此（check: `go test -race ./internal/filestore -run 'TestLocalDriver_Device|TestIsFallenThrough'`）。
- [x] 1.3 (deps: none) **范围修正**：`ContentTypeForKey` 的 `.svg` 分支**保持不变**——`internal/spatial` 合法支持 SVG 底图（`internal/spatial/handler_test.go:462-471`），改源表会破坏底图渲染。改为在 `internal/filestore/key_content_type_test.go` 固化整张扩展名表（含 svg、webp、mp4 与未知回退），把「媒体读取不得内联 svg」的职责明确留给 `mediafile` 的 `SafeContentType`（4.1/4.2/4.3）（check: `go test -race ./internal/filestore -run TestContentTypeForKey`）。

## 2. Mediafile 收敛为 store-only

- [x] 2.1 (deps: none) 删除 `internal/mediafile/resolver.go`、`device_unix.go`、`device_other.go`、`resolver_test.go`；删除 `contract.go` 的 `DeviceInspector`、`provider.go` 的 `NewDeviceInspector`/`storageDeviceInspector`/`deviceInspectorMountAdapter`、`module.go` 的 `NewMediaFileComponents`、`service.go` 的 `NewService`/`syncLocalManager`/`StoreOptions.Provider`/`StoreOptions.Inspector`/`Service.{provider,inspector,mu,rootPath,localMgr}`；`resolveStore` 改为「`s.store == nil` → `apperr.Unavailable`，否则直接返回」（不新增 `Close()`：本地 Manager 归 `internal/app` 的 `fileStoreLifecycle` 所有）（check: `go build ./internal/mediafile && go vet ./internal/mediafile`）。
- [x] 2.2 (deps: 2.1) 更新 `internal/app/app.go` 的 `mediaFileParams`（删 `Inspector`）与 `provideMediaFile`（只传 `Store`/`DeliveryMode`/`Logger`），并把 `internal/app/media_router_test.go:96-100` 改为 `NewMediaFileComponentsWithStore` + `filestore.NewLocalDriver(filestore.LocalConfig{RootDir: mediaRoot})`，保留真实 `audithttp` 中间件与 `auditSvc.Stop(ctx)`（check: `python3 native/scripts/build.py go test -race ./internal/app -run TestMediaRoutesProduceNoAuditRecords`）。
- [x] 2.3 (deps: 2.1) 重写 `internal/mediafile/service_test.go` 与 `handler_test.go` 的 fixture：用 `NewLocalDriver(LocalConfig{RootDir: t.TempDir()})` 注入 `Store`，删除 `stubRootProvider`/`recordingInspector` 与 provider 热切换用例，保留「空 Store → 503」「目录 → `MEDIA_NOT_A_FILE`」「并发 `-race`」等等价覆盖（check: `go test -race ./internal/mediafile/...`）。
- [x] 2.4 (deps: 2.1) 在 `internal/mediafile/provider.go` 给 `storageMediaRootProvider.MediaRoot` 补 `p == nil || p.service == nil` 守卫（返回 `apperr.Unavailable`），并新增 `provider_test.go` 覆盖 nil provider、nil storage service、`GetConfig` 失败与 `DeliveryMode` 既有回退（check: `go test -race ./internal/mediafile -run TestProvider`）。

## 3. 错误 Kind 与 503 契约

- [x] 3.1 (deps: 1.1, 2.1) 把 `MEDIA_ROOT_UNAVAILABLE` 的全部 `apperr.Internal(...)` 改为 `apperr.Unavailable(...)`（code/文案不变）：`internal/mediafile/service.go`、`internal/filestore/{local,manager,s3,memory,types}.go`（check: `go test -race ./internal/filestore ./internal/mediafile`）。
- [x] 3.2 (deps: 3.1) 删除 `internal/mediafile/handler.go:66-88` 的 `writeMediaError` 及过期注释，三个 handler 直接 `httputil.WriteError`，清理 `errors`/`apperr` 导入（check: `go vet ./internal/mediafile`）。
- [x] 3.3 (deps: 3.2) 补测试：空 Store → 503、本地掉盘 → 503、S3 `context.Canceled`/超时 → 503、未知读取失败 → 500 `MEDIA_ENTRY_UNREADABLE`，并断言响应 `code`/`message` 走 `Accept-Language`（check: `go test -race ./internal/mediafile -run 'TestHandler|TestService'`）。

## 4. 响应头安全（MIME）

- [x] 4.1 (deps: 2.1) 在 `internal/mediafile/handler.go` 新增导出 `SafeContentType(name, provided string) (string, bool)`：扩展名白名单 `mp4/jpg/jpeg/png/webp`；`provided` 去参数、小写后仅白名单内生效；其余 `application/octet-stream`（check: `go test -race ./internal/mediafile -run TestSafeContentType`）。
- [x] 4.2 (deps: 4.1) `ServeContent` 改用 `SafeContentType`，无条件写 `X-Content-Type-Options: nosniff`，非内联类型用 `mime.FormatMediaType("attachment", …)` 写 `Content-Disposition`；删除 `info.ContentType` 盲回退与「永不 attachment」注释（check: `go test -race ./internal/mediafile -run TestHandler`）。
- [x] 4.3 (deps: 4.2) 补 handler 测试：`.svg` 文件名 → octet-stream+attachment；远端 `text/html` → octet-stream；远端 `image/png; charset=binary` → 内联 png；未知扩展名 → octet-stream；`200/206/HEAD/416` 与多 Range 行为不回归（check: `go test -race ./internal/mediafile -run 'TestHandler_Content'`）。

## 5. 命名与 Swagger

- [x] 5.1 (deps: 4.2) 重命名类型与转换函数：`MediaEntry`→`MediaEntryResponse`、`MediaRootInfo`→`MediaRootStatus`、`MediaDirectories`→`MediaDirectoriesInfo`，同步 `model.go`/`service.go`/`handler.go` 的 `@Success {data=…}`（check: `go vet ./internal/mediafile`）。
- [x] 5.2 (deps: 5.1) 补齐 Swagger：`GetContent` 追加 `@Router /media/content/{path} [head]`、`@Success 302`、`@Failure 500`；`GetRoots`/`GetEntry` 追加 `@Failure 401`（check: `go vet ./internal/mediafile`）。
- [x] 5.3 (deps: 5.2) 更新 `internal/mediafile/**/*_test.go` 中的类型名断言（含 `remote_media_test.go`），确保无旧名残留（check: `go test -race ./internal/mediafile/...`）。

## 6. 告警参考图投递（faces 签名分支）

- [x] 6.1 (deps: none) 在 `internal/record/events.go` 的 `FaceEventData` 增加 `FaceID string \`json:"-"\``，在 `internal/record/service.go:934-943` 的 `eventFromRecognition` 填 `rec.MatchedFaceID`；新增测试断言 `json.Marshal(AlarmEvent)` 不含 `face_id`/内部主键（check: `python3 native/scripts/build.py go test -race ./internal/record -run 'TestEvent|TestAlarm'`）。
- [x] 6.2 (deps: none) 在 `internal/person/service.go` 新增 `OpenFaceImageByFaceID(ctx, faceID)`（`GetFace` → `faceObjectKey` → `fileStore.Open`，复用 `faceLookupError`/`mapFaceOpenError`），并覆盖存在、不存在、跨人、根不可用（check: `go test -race ./internal/person -run TestOpenFaceImage`）。**执行说明**：测试落在 `internal/person/filestore_test.go`（`TestOpenFaceImageByFaceID`）；「跨人」一项在语义上不适用——该方法刻意不含 person 维度（调用方只有 face 主键），人员域隔离由既有 `OpenFaceImage(personID, faceID)` 的单测继续覆盖。
- [x] 6.3 (deps: 4.1, 6.2) `internal/alertpush/signing.go` 的前缀检查改为 `snapshots/` 或「单段 `faces/<faceID>`」，`ErrPathNotAllowed` 语义不变；`internal/alertpush/signed_media.go` 增加 `FaceImageReader` 接口与 `faces/` 分派（`filestore.SplitKey`，校验单段 faceID，`mediafile.SafeContentType` + `nosniff` + `http.ServeContent`），`NewSignedMediaHandler` 增加 `faceReader` 参数（check: `python3 native/scripts/build.py go test -race ./internal/alertpush -run 'TestURLSigner|TestSignedMedia'`）。
- [x] 6.4 (deps: 6.1, 6.3) `internal/alertpush/images.go`：`imageCandidate` 增加 `faceID`，参考图优先用 `generateSignedURL(base, signer, "faces/"+faceID, ttl)`（`sizeBytes` 留 nil），无 signer/无 faceID 时保持旧 `relPath` 回退；`newImageInfo` 按扩展名给出 jpeg/png/webp（check: `python3 native/scripts/build.py go test -race ./internal/alertpush -run 'TestResolveImage|TestPresign'`）。
- [x] 6.5 (deps: 6.3) 装配：`alertpush.Options` 增加 `FaceImages`，`internal/app/app.go` 的 `alertPushParams` 增加 `*person.Service` 并传入；`alertpush` 不 import `internal/person`（check: `python3 native/scripts/build.py go test -race ./internal/alertpush -run TestSignedMedia`）。
- [x] 6.6 (deps: 6.4, 6.5) 端到端测试：合法 faces URL 200/`image/jpeg`；过期/篡改/`faces/../x`/`faces/a/b`/空 faceID → 403；人脸不存在 → 404；`snapshots/` 不回归；限流 429；Dispatcher 载荷含 `faces/<id>` 参考图且不含内部 face 主键（check: `python3 native/scripts/build.py go test -race ./internal/alertpush`）。

## 7. 其余测试缺口与 fixture 漂移

- [x] 7.1 (deps: 3.3) 在 `internal/mediafile/handler_test.go` 的 `TestHandler_ServiceErrorCodesHaveLocalizedMessages` 断言表补 `PRESIGN_UNSUPPORTED` 三个语种（check: `go test -race ./internal/mediafile -run TestHandler_ServiceErrorCodesHaveLocalizedMessages`）。
- [x] 7.2 (deps: 4.3) 补 `ExistsInSpool=true` 时 `ResolveRedirect` 返回 `("",false,nil)`、不产生 302 的用例（check: `go test -race ./internal/mediafile -run 'TestService_|TestRemote'`）。
- [x] 7.3 (deps: none) 把 `internal/spatial/service_test.go:228,297` 与 `web/src/features/spatial/api/spatial-api.test.ts:112` 的 `crops/`、`faces/` fixture 改为 `snapshots/...`（check: `go test -race ./internal/spatial` 且 `cd web && pnpm test -- src/features/spatial/api/spatial-api.test.ts`）。

## 8. 规格、规则与生成物

- [x] 8.1 (deps: 5.3, 6.6) 更新 `.luoshu/specs/backend/mediafile-guidelines.md`：错误表改 `KindUnavailable`（删除「503 必须显式构造/writeMediaError」段落）、§3.3 改 MIME 白名单 + `nosniff` + 非内联 attachment、删除全部 `resolver.go` 引用并说明 store-only、补命名表与 `faces/` 不可路径寻址（check: `! grep -rn "resolver.go\|writeMediaError" .luoshu/specs/backend/mediafile-guidelines.md`）。
- [x] 8.2 (deps: 6.6) 更新 `.luoshu/specs/backend/alertpush-guidelines.md`：`/media/signed/*path` 的 `faces/<faceId>` 分支、参考图投递链路、限流与 404/403 语义（check: `grep -n "faces/<faceId>\|faces/<face_id>\|faces/" .luoshu/specs/backend/alertpush-guidelines.md`）。
- [x] 8.3 (deps: 2.1) 更新 `.luoshu/specs/backend/directory-structure.md:78`（补 `internal/filestore`，注明 `mediafile` 不 import `person`）与 `.luoshu/specs/backend/filestore-guidelines.md`（运行期 `st_dev` 比对与不可判定边界）（check: `grep -n "filestore" .luoshu/specs/backend/directory-structure.md`）。
- [x] 8.4 (deps: 2.1) 把 `.luoshu/rules/data/media-storage-boundary.md:17` 的 `[根解析](../../../internal/mediafile/resolver.go#L46-L172)` 改为 `internal/filestore/local.go` 的根句柄/设备校验位置（check 修正：判定范围为 `.luoshu/rules/` 与 `.luoshu/specs/` —— `.luoshu/archive/**` 是不可改动的历史归档（N7），本变更自己的 `design.md`/`tasks.md`/`verify.md` 也自然会提到旧路径；实际检查：`! grep -rn "mediafile/resolver.go" .luoshu/rules/ .luoshu/specs/`）。
- [x] 8.5 (deps: 5.2, 6.5) 重新生成 Swagger 并核对：`make api-docs`，确认 `internal/apidocs` 出现 `mediafile.MediaEntryResponse` / `mediafile.MediaRootStatus` / `mediafile.MediaDirectoriesInfo`，且 `/media/content/{path}` 同时含 get 与 head（check: `make api-docs && git diff --stat internal/apidocs`）。
