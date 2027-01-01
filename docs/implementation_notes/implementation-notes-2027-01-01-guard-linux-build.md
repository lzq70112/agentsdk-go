# 实现笔记 — 卫生票：pkg/guard Linux 构建修复（2027-01-01）

仓库：agentsdk-go-sdk（只落盘，未 commit/add）
范围文件：新增 `pkg/guard/shortname_unix.go`（未改动任何既有文件）

## 问题
`GOOS=linux GOARCH=amd64 go build ./pkg/guard/` 失败：`shortname.go:23-24` 引用 `runtime_windows` / `shortPathWindows`，二者只定义在 `shortname_windows.go`（无 build tag 反向 stub），Linux 下 undefined。既有基线缺陷，Windows 构建不受影响。

## 修法
按仓内既有约定（`pkg/api/runtime_helpers_unix.go` 等 16 个 `*_unix.go` 均用文件名后缀 + `//go:build !windows`），新增 `pkg/guard/shortname_unix.go`：

- `runtime_windows()` 返回 `false`（Linux 下 `shortPath` 短路返回空串，调用方跳过短名判定，语义与注释一致）。
- `shortPathWindows()` 返回 `("", ErrShortPathUnsupported)`（仅 stub，Linux 下实际不可达——`runtime_windows()==false` 已短路；返回该错误保持签名一致）。

Windows 侧 `shortname_windows.go` 未动，语义不变。

## 核验（2027-01-01，均实测）
- Windows：`go build ./...` 通过；`go vet ./pkg/guard/` 通过；`go test ./pkg/guard/ -count=1 -v` = 18 PASS / 2 SKIP（基线一致）。
- Linux 交叉：`GOOS=linux GOARCH=amd64 go build ./...` 全仓通过；`GOOS=linux GOARCH=amd64 go vet ./pkg/guard/` 通过。

## 未验证
- 未在真实 Linux 主机上原生编译/运行（仅 GOOS 交叉编译 + 交叉 vet）。
