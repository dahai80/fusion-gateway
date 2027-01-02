---
doc_id: fusion-gateway/ohos-cn
product: fusion-gateway
class: core
entry: developer
doc_type: guide
title: { zh: "鸿蒙 (HarmonyOS NEXT) 运行指南", en: "Running on HarmonyOS NEXT" }
audience: engineer
status: draft
version: 0.9.286
updated: 2026-12-30
owner: "@dahai"
source_of_truth:
  - scripts/hap-stage.sh
  - scripts/ohos/hap-smoke.sh
  - config.ohos.yaml
---

# fusion-gateway 鸿蒙 (HarmonyOS NEXT) 运行指南

fusion-gateway 以 debug 签名的 HAP 载体壳（`hap/fusion-gateway-shell`）方式
运行在鸿蒙 NEXT 零售机上。网关本体是一个 Go **c-shared 动态库**
（`libgateway.so`），由应用进程 dlopen 后在进程内运行 —— 不需要（也不允许）
exec 应用自带的二进制，原因见"已知限制"。

## 实现原理

Go 没有官方 `GOOS=ohos` 目标。鸿蒙 NEXT 设备内核为 Linux，但 C 库是
**musl**，因此网关以 `GOOS=linux GOARCH=arm64` 开启 CGO、链接鸿蒙 musl
交叉工具链构建（与 Docker/CI 的静态 linux 产物是两条不同路径）：

```bash
CGO_ENABLED=1 GOOS=linux GOARCH=arm64 \
    CC=<DevEco>/sdk/default/openharmony/native/llvm/bin/aarch64-unknown-linux-ohos-clang \
    go build -tags "ohos netgo osusergo" -buildmode=c-shared -trimpath \
    -ldflags="-s -w" -o dist/ohos/libgateway.so ./cmd/gateway
```

`scripts/hap-stage.sh` 就是按这套环境构建并预置载荷：

- `dist/ohos/libgateway.so` → `entry/libs/arm64-v8a/libgateway.so`
- `config.ohos.yaml` → `entry/src/main/resources/rawfile/config.ohos.yaml`

运行时模型（`cmd/gateway/ohos_child.go`、`entry/src/main/cpp/gateway_spawn.cpp`）：

1. ArkTS 调用 `libgateway_spawn.so` 导出的
   `startGatewayInProcess(libPath, entryParams)`。
2. 原生辅助层 dlopen `libgateway.so`，在**应用进程内**的分离 pthread 上执行
   导出函数 `Main(args *C.ohos_ncp_args)`（SELinux 禁止 execv 应用自带
   二进制，且手机上 `startNativeChildProcess` 返回 801 —— dlopen 应用自身
   native 库才是系统放行的路径）。
3. `Main` 解析 `entryParams` JSON `{"config": <绝对路径>, "home":
   <filesDir>}`，chdir 到 `home`，以解包出的 `config.ohos.yaml` 启动常规网关
   运行时。
4. fd 2 重定向到 `<home>/gateway.stderr.log`，Go runtime fatal、panic 与
   slog 输出都可检查（应用沙箱默认把 stderr 丢进 /dev/null）。
5. `stopGateway` 向**自身**发 SIGTERM；Go 的 `signal.Notify` 拦截后执行优雅
   退出，不会杀掉整个应用。

NAPI 接口：`startGatewayInProcess` / `stopGateway` / `isRunning` /
`exitCode`。

## musl 引导补丁（工具链）

以 c-shared 方式构建面向 musl 系统的 Go 动态库存在根本性错配：**musl 调用
`.init_array` 构造函数时传零参数**，而 glibc/Bionic 会给共享库入口
`_rt0_arm64_lib` 传 `(argc, argv)`。未打补丁的 Go runtime 会把垃圾值当作
argc/argv 存下来。这在小店真机（SGT-AL10 / NEXT 6.0.0）上造成实际 cppcrash，
问题分三层剥离：

1. **零参数构造函数** → `_rt0_arm64_lib` 把寄存器 R0/R1 的垃圾值当作
   argc/argv。
2. **auxv 位于 environ 之前** —— Go 的 `runtime.sysargs` 从 argv/envp 之后
   向前扫描找 auxv，但 appspawn 进程里真实 auxv 在原始栈上位于 `environ`
   **之前**，向前扫描一无所获，`schedinit` 死于
   `fatal error: failed to get system page size`。
3. **os.Args 为空** —— argv 合成之后，`argc=0` 会让 `pflag.init` 的
   `NewFlagSet(os.Args[0], ...)` panic（`index out of range [0] with
   length 0`）。

修复：C 辅助函数 `x_cgo_ohos_lib_args`（位于补丁后工具链的
`src/runtime/cgo/gcc_ohos.c`，由 `_rt0_arm64_lib` 在 `#ifdef GOOS_linux`
下调用）为 runtime 合成一段连续的进程栈：

```
fake[0]         = "gateway"        argv[0]（argc = 1 —— pflag 要求 os.Args 非空）
fake[1]         = NULL             argv 终止符
fake[2..envc+1] = environ 条目     envp 字符串（真实环境变量）
fake[envc+2]    = NULL             envp 终止符
auxv 键值对     = tag/value        通过 musl getauxval() 查询
最后一对        = AT_NULL, 0       auxv 终止符
```

这段内存连续，因此 sysargs 的向前扫描恰好落在 auxv 键值对上，
`goenvs_unix` 也能恢复真实环境变量。若 musl 的 getauxval 查不到 AT_PAGESZ，
会兜底为 4096。

补丁复现：完整补丁后工具链约 232 MB（go1.26.12），**仅本机保留、严禁提交**
（`.toolchain-ohos/` 已加入 gitignore）。6 个被改动的文件已在仓库内
`scripts/ohos/_toolchain-patch/` 下按字节一致保存（前缀 `_` 是为了让
`go build ./...` 不会把它们当包源码编译）：

- `runtime/asm_arm64.s` —— `_rt0_arm64_lib` 在 `#ifdef GOOS_linux` 下带
  CBZ 保护地调用辅助函数
- `runtime/cgo.go`
- `runtime/cgo/callbacks.go` —— 声明 `_cgo_ohos_lib_args`
- `runtime/cgo/gcc_ohos.c` —— 辅助函数本体
- `runtime/tls_arm64.h` —— `GOOS_linux` 下启用 `TLSG_IS_VARIABLE`
- `runtime/tls_arm64.s` —— tls_g 数据放置（musl GAP_ABOVE_TP 方案）

应用方法：把 6 个文件覆盖到干净的 Go 1.26.12 源码树，重建工具链并使其
支持 `GOOS=linux GOARCH=arm64`。验收标准是跑通冒烟脚本
（`scripts/ohos/hap-smoke.sh`）。

## 平台子系统

| 子系统 | 鸿蒙上的状态 | 关闭方式 |
|---|---|---|
| 路由遥测 SHM（`internal/shm`，darwin shm_open / linux memfd） | 关闭 | `routing.telemetry.shm_enabled` 为 opt-in 默认 false（`internal/config/config.go:354`）；`config.ohos.yaml` 不设置该键 |
| 媒体 / fusion-shm dylib（`internal/media`） | 关闭 | darwin 专属 dlopen，默认关闭 |
| IOKit GPU 指标 | 关闭 | `hardware.iokit.enabled: false` |
| gopsutil 内存/CPU | 关闭 | 无鸿蒙实现 —— `hardware.gopsutil.enabled: false`，避免每个采集周期刷错误日志 |
| Swap 换页速率采样 | 关闭 | `hardware.swap.page_rate_sampling: false`（`/proc/vmstat` 可能不存在） |
| MLX 指标 | 关闭 | 设备侧无 fusion-mlx 引擎：`hardware.mlx_metrics.enabled: false` |
| flock / SO_REUSEPORT / 信号 | 真机已验证 | 通用 `unix` build tag 路径；已有兜底实现（`reuseport_other.go`、`pressure_other.go`） |

## 构建与安装

前置条件：装有 OpenHarmony SDK 的 DevEco Studio（同时提供
`aarch64-unknown-linux-ohos-clang` 交叉工具链与 `hdc`）、Go 1.26+。

```bash
sh scripts/hap-stage.sh
# 然后用 DevEco Studio 打开 hap/fusion-gateway-shell，生成调试证书/Profile，
# 执行 hvigor assembleHap
```

产物：`hap/fusion-gateway-shell/entry/build/default/outputs/default/entry-default-signed.hap`
（debug 签名 HAP 可直接安装零售机 —— 标准开发路径）。

## 冒烟验证

```bash
sh scripts/ohos/hap-smoke.sh
```

一条命令完成：安装 HAP（`hdc install -r`）、拉起
`com.fusion.gateway.harmonyos/EntryAbility`、转发
`host tcp:11632 → device tcp:11432`（11632 是
`architecture/port-registry.yaml` 中登记的一次性实验端口；host 侧故意不用
11432，避免本机开发网关造成假阳性 200），并轮询 `/healthz` 最长 120s。
**窗口期内请在应用内点击 "Start gateway"。** 成功时打印 healthz 响应体与
`SMOKE PASS`；失败时移除端口转发并打印应用日志路径（fail-visible）。

真机调试入口：`hdc shell "hilog | grep GatewayManager"`，以及应用沙箱内
`/data/app/el2/100/base/com.fusion.gateway.harmonyos/haps/entry/files/gateway.stderr.log`。

## 已知限制

- **SELinux exec 策略（SGT-AL10 / NEXT 6.0.0 真机实测）**：shell 域无法
  exec 推送到 `/data/local/tmp` 的二进制；应用沙箱也无法 exec 自己
  `files/` 目录内的二进制（即使 mode 0700，execv 仍返回 EACCES），手机上
  `startNativeChildProcess` 返回 801。这就是为什么上文 c-shared 进程内
  模型是唯一可行路径；零售机上所有旁路（`chcon`、`setenforce`、
  `hdc root`/`smode`、`/system/bin/hnp`）均已验证走不通。
- **可写路径**：不同设备沙箱差异较大 —— `config.ohos.yaml` 中的
  `store.data_dir` 与 `observability.log_file` 默认指向部署目录旁的相对
  路径，请按设备调整。
- **认证**：`config.ohos.yaml` 默认 `auth.enabled: false`，保证裸设备能通过
  `/healthz`。对外暴露前必须设置 `master_key` + `api_keys`（server.host
  仅绑 `127.0.0.1`；端口 11432 在 `architecture/port-registry.yaml` 中为
  fixed，禁止改动）。
- **硬件指标**：内存/CPU/GPU 信号不可用，路由器将在无硬件过载信号的模式下
  工作。
- **生命周期**：网关运行在应用进程内 —— 关闭/强杀应用会连带终止网关。
  若需后台保活，可考虑申请长时任务。
