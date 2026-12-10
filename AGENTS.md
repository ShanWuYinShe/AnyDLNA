# AnyDLNA

Go + Wails v2 桌面应用：把在线视频（yt-dlp 解析 YouTube/B 站等）与本地任意格式视频投到局域网 DLNA 电视/盒子。

通用约束以全局 `~/AGENTS.md` 为准，本文件只做项目特有补充。

## 关键事实

- 默认测试套件无需外部工具（依赖二进制的用例缺失时自动 skip）；仅集成测试需要系统 PATH 上的 `ffmpeg`、`yt-dlp`、`qjs`，缺失时先 `brew install ffmpeg yt-dlp quickjs`（查找链与 PATH 补齐原理见 README.md）。CI 以同口径命令执行（`go test -race ./...`，并清空集成测试环境变量）；`./scripts/test.sh`（`RACE=1` 启用竞态检测）供本地使用，调试单个用例时按 README「测试」直接跑单包命令。
- 构建发布走 `scripts/build-app.sh`；对外部工具做 pin 版本打包走 `scripts/bundle-tools.sh`（下载物经 sha256 pin 校验，升级版本需同步更新哈希）。
- `frontend/` 是纯原生 JS（无 package.json、无构建链），不要为它引入打包工具；`frontend/wailsjs/runtime/package.json` 是 Wails 生成文件，属此约定的例外，勿手改、勿据此认为存在前端构建链。
- `cmd/faketv` 是模拟 DLNA 电视，供 `internal/media` 的 faketv E2E 与手动试用；`negotiation_itest_test.go` 用的是真实设备（`ANYDLNA_TV_HOST`）。
- 功能说明与依赖查找链详见 README.md。

## 并发约定（app.go）

`app.go` 中的两把锁职责严格区分，修改时务必遵守：

- `a.mu` 只保护内存状态，**临界区内绝不做网络、进程或等待用户的操作**；
- `app.castMu` 串行化投屏相关操作，耗时的 I/O（设备能力查询、yt-dlp 解析、设备 SOAP 调用、转码进程回收）在持有 `castMu`、但不持有 `a.mu` 的情况下执行。

违反该约定会导致 `a.mu` 被长时间占用，进而让**所有前端 IPC 挂起**（表现为「点了投屏没反应」），`app_test.go` 中的回归测试会捕获这类问题。

诊断日志请用 `a.logf`（标准库）而非 `runtime.Log*`：Wails 的 runtime 日志在上下文不是生命周期上下文时会 `log.Fatalf` 直接终止进程，诊断信息不该有这种后果。


## CI 门禁与本地验证分工

重活（全量测试、构建、打包、E2E、镜像构建）一律交给 GitHub Actions，本地只跑秒级检查；
PR 流程按全局 skill `github-ci-flow` 执行。

- 本地（提交前，秒级；本机实测均不超过 2 秒）：

  ```bash
  gofmt -l $(git ls-files '*.go')   # 应无输出
  go vet ./...
  go build ./...                    # 只验证本机平台可编译
  ```

- CI 覆盖（`.github/workflows/ci.yml`，单 job `ci`）：gofmt 检查 → `go vet ./...` →
  清空集成测试环境变量（清单与 `scripts/test.sh` 的 unset 同步）→ `go test -race ./...` →
  darwin-arm64 / darwin-amd64 / windows-amd64 / linux-amd64 四目标交叉编译校验（CI 按目标循环执行 `GOOS=... GOARCH=... go build ./...`）。全量测试与竞态检测以 CI 结果为准。
- 另有每周 fuzz workflow（`.github/workflows/fuzz.yml`，周一 03:00 UTC + 手动触发）：
  对 6 个解析器 fuzz 目标各跑 30s；PR 门禁只执行种子语料，不跑长时间 fuzz。
- CI 覆盖不到、必须本地/真机验证的：`ANYDLNA_*` 集成测试需要真实媒体样本、在线流（ffmpeg/yt-dlp）、浏览器
  Cookie、局域网组播或真实 DLNA 设备（命令见 README「测试」），CI 不跑。
- 发布走 GitHub Release（`.github/workflows/release.yml`）：tag 推送（`v*`）或手动触发（补发已有 tag）时，
  在 macOS arm64 runner 上构建 → 校验版本与 tag 一致 → zip → 创建 Release 并上传产物（adhoc 签名，仅本机可用）。
  测试与交叉编译由 `ci.yml` 在同 commit 负责，Release workflow 不重复跑；发版前 CI 必须全绿（tag 纪律见 git-workflow）。
- 对外分发（免 Gatekeeper 拦截）仍按 RELEASE.md 在本机手动完成 Developer ID 签名 → 公证 → staple；
  GitHub Release 产物为 adhoc 签名，仅本机可用。
