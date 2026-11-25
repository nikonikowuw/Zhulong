# 静态验收契约：2026-11-25-mediafile-hardening

> Verify 阶段在独立上下文对照本文件与 `base_commit`（`d69c2779f514566c1b0a45c82f7723f07af9ef47`）的完整 diff 执行；只写 `verify-report.md`，不改业务源码、不改本文件。逐项勾选，不得弱化或跳过断言。

## 验收标准

- [ ] **V1 运行期掉盘检测生效**：`go test -race ./internal/filestore -run 'TestLocalDriver_Device|TestIsFallenThrough'` 通过；同一 root 句柄下设备号一致的文件可读，`st_dev` 失配返回 503 `MEDIA_ROOT_UNAVAILABLE`；`hasDev=false`（非 Unix）直接放行；`faces`/`maps` override 根使用各自设备号。
- [ ] **V2 `MEDIA_ROOT_UNAVAILABLE` 全链路为 503**：`! grep -rn 'apperr.Internal(\s*"MEDIA_ROOT_UNAVAILABLE"' internal/`；`grep -rn 'MEDIA_ROOT_UNAVAILABLE' internal/` 的结果全部为 `apperr.Unavailable`；`go test -race ./internal/mediafile -run 'TestHandler|TestService'` 中空 Store、掉盘、S3 取消均为 503，未知读取失败为 500 `MEDIA_ENTRY_UNREADABLE`。
- [ ] **V3 响应头安全**：`go test -race ./internal/mediafile -run 'TestSafeContentType|TestHandler_Content'` 通过；`.svg` 与远端 `text/html` 得到 `application/octet-stream` + `Content-Disposition: attachment` + `X-Content-Type-Options: nosniff`；`mp4/jpg/png/webp` 内联且无 `Content-Disposition`；`image/png; charset=binary` 归一化为内联 `image/png`。
- [ ] **V4 Range 行为不回归**：`go test -race ./internal/mediafile -run 'TestHandler_Content|TestHandler_Range'` 覆盖的 13 例 RFC 7233 契约（`bytes=abc`→416、`bytes=-0`→206 零体、上界越界截断、多 Range `multipart/byteranges`、`If-Range` 不匹配→200）全部通过。
- [ ] **V5 命名合规**：`! grep -rn '\bMediaEntry\b\|\bMediaRootInfo\b\|\bMediaDirectories\b' internal/mediafile internal/apidocs --include=*.go`；`grep -n 'MediaEntryResponse\|MediaRootStatus\|MediaDirectoriesInfo' internal/apidocs/swagger.json` 有定义；无 `*DTO` 类型名。
- [ ] **V6 Swagger 覆盖完整**：`internal/apidocs/swagger.json` 的 `/media/content/{path}` 同时含 `get` 与 `head`；`/media/content/{path}` 含 `302`、`500`；`/media/roots` 与 `/media/entries/{path}` 含 `401`。
- [ ] **V7 死代码清除**：`internal/mediafile/{resolver.go,device_unix.go,device_other.go,resolver_test.go}` 不存在；`! grep -rn 'newResolver\|DeviceInspector\|syncLocalManager\|NewService(\|NewMediaFileComponents(' internal/ --include=*.go`（`NewServiceWithStore`/`NewMediaFileComponentsWithStore` 除外）；`mediafile` 包内无 `internal/camera`、`internal/engine` 导入。
- [ ] **V8 faces 签名分支安全**：`python3 native/scripts/build.py go test -race ./internal/alertpush -run 'TestSignedMedia|TestURLSigner'` 通过；`faces/<合法ID>` 200；`faces/../x`、`faces/a/b`、空 ID、篡改 `sig`、过期 `exp` 全部 403；文件不存在 404；`snapshots/` 既有行为与错误码不变；`recordings/`/`exports/` 不因该分支变得可用。
- [ ] **V9 参考图链路真实可用**：Dispatcher 载荷的 `ImageRoleReference` URL 形如 `/api/v1/media/signed/faces/<id>?exp=…&sig=…` 且可被 V8 的验签路径 200；`record.FaceEventData` 的 JSON 序列化不含内部 face 主键（`json:"-"` 生效）；人脸删除后同一 URL 返回 404 而非 500。
- [ ] **V10 静态检查与编译**：`go vet ./internal/mediafile ./internal/filestore ./internal/person`、`python3 native/scripts/build.py go vet ./internal/record ./internal/alertpush ./internal/app` 均无输出；`gofmt -l internal cmd` 为空；`go build ./internal/mediafile && go build ./internal/filestore` 通过。
- [ ] **V11 全量门禁**：`make go-check` 通过（含 `go vet`/`go test -race`/`native/tests/run_go_bridge_tests.py`）；`cd web && pnpm test -- src/features/spatial/api/spatial-api.test.ts` 通过；`go test -race ./internal/spatial` 通过。
- [ ] **V12 规格与规则一致**：`.luoshu/specs/backend/mediafile-guidelines.md` 不含 `resolver.go` / `writeMediaError` / 「`KindToHTTPStatus` 没有 503 分支」表述，且错误表 `MEDIA_ROOT_UNAVAILABLE` 的 Kind 为 `KindUnavailable`；`.luoshu/specs/backend/alertpush-guidelines.md` 记录 `faces/<faceId>` 分支；`.luoshu/specs/backend/directory-structure.md` 的 `internal/mediafile` 依赖行含 `internal/filestore`；`.luoshu/rules/data/media-storage-boundary.md` 不再链接 `mediafile/resolver.go`。

## 负向边界（不得发生）

- [ ] **N1 只读边界未被放宽**：`internal/mediafile` 未新增 `ReadDir`/`Readdirnames`/`os.ReadDir`、写/删/移动、转码、缩略图或目录列举端点；路由仍恰好为 `/media/roots`、`/media/entries/*path`、`/media/content/*path`（GET+HEAD）。
- [ ] **N2 媒体命名空间白名单未被扩大**：`filestore.ValidateMediaKey` 仍只放行 `recordings`/`snapshots`/`exports`；`faces/`、`maps/` 仍不可经 `/media/content` 或 `/media/entries` 访问。
- [ ] **N3 签名与限流未被削弱**：HMAC-SHA256 + 32B 密钥 + `exp`/`sig` 载荷格式未变；`/media/signed/*path` 仍挂 120 req/min + burst 8；未新增未签名公开媒体路径。
- [ ] **N4 数据库不变**：`internal/database/migrations/` 无新增或修改文件；无 `AutoMigrate`。
- [ ] **N5 静态链接边界未破**：`internal/mediafile`、`internal/filestore` 未引入 `internal/engine`/`internal/camera`；两者的 `go test -race` 仍是裸 `go test` 可跑。
- [ ] **N6 架构分层未反转**：`internal/alertpush` 未 import `internal/person`（只用自身 `FaceImageReader` 接口）；`internal/mediafile` 未 import `internal/person`；Fx 装配仅出现在 `internal/app`。
- [ ] **N7 范围外文件未被改动**：`internal/record/retention.go`、`internal/recording/**`、`web/src/**`（除 `features/spatial` 测试）、`.luoshu/archive/**`、`.trellis/**` 与 `packages/**` 无 diff。
- [ ] **N8 无新增裸错误/裸 JSON**：handler 中无 `c.JSON`、无 `panic`、无 `_ = fn()`；错误一律 `httputil.WriteError`/`httputil.NewError`，成功一律 `httputil.Success`。
- [ ] **N9 无全局可变状态**：新增包级变量只能是只读表（`inlineContentTypes`）或编译好的 `*regexp.Regexp`；不得引入可写全局或把 `context.Context` 存入结构体。

## 门禁命令（必须全部干净通过，不得跳过）

```bash
# 1) 目标包增量
go test -race ./internal/filestore ./internal/mediafile
go test -race ./internal/person
python3 native/scripts/build.py go test -race ./internal/alertpush
python3 native/scripts/build.py go test -race ./internal/record -run 'TestEvent|TestAlarm'
python3 native/scripts/build.py go test -race ./internal/app -run TestMediaRoutesProduceNoAuditRecords
go test -race ./internal/spatial
cd web && pnpm test -- src/features/spatial/api/spatial-api.test.ts && cd ..

# 2) 静态检查
gofmt -l internal cmd          # 期望空输出
go vet ./internal/mediafile ./internal/filestore ./internal/person
python3 native/scripts/build.py go vet ./internal/record ./internal/alertpush ./internal/app

# 3) 生成物与全量门禁
make api-docs
make go-check
```

失败处理：任一项失败即判 `FAIL`，在 `verify-report.md` 记录命令、实际输出与对应任务号；不得通过放宽断言、`t.Skip`、删除测试或修改 `verify.md` 使其通过。
