# Mika + 内嵌 Tailscale

把 **Tailscale 直接跑进 Mika App 进程里**，走 `tsnet` 用户态网络栈（gVisor netstack）：

- **不建 TUN、不申请 `VpnService`** —— 安卓整个系统只有**一个** VPN 槽位，这个方案一个都不占，所以你原本开着的梯子/代理照常工作。
- 手机对公网**仍然不可达**，只接受你自己 tailnet 里的连接。
- Mika 原有的 MCP（"连接电脑"）多出一条可用通道：USB / 局域网 / **tailnet**，三者并存，请求进来统一桥到 `127.0.0.1`，所以**地址白名单和 MCP token 鉴权全部照旧生效**。
- 不需要在手机上开端口、不需要公网 IP、不需要 VPS 中转。

## 为什么不是官方 Tailscale 客户端

官方 Android 客户端自己占 `VpnService`。开了它，别的梯子就打不开；开了别的梯子，它就打不开。两者互斥。
`tsnet` 是 Tailscale 官方的**用户态**实现（`tailscale.com/tsnet`），在进程内建一个自己的网络栈，字节流不经过系统 VPN。

## 结构

```
0001-mika-embedded-tailnet.patch   # 对 Mika 源码的改动（21 个文件）
tailnet/                           # 独立的 Go 模块，编译成 tailnet.aar
  tailnet.go                       # Node: Start / IP / LoginURL / BridgeToLocal / Stop
  ifgetaddrs_android.go            # Android 网卡枚举兜底（见下方坑）
  bridge_test.go
build-tailnet-aar.sh               # 一键出 tailnet.aar
```

## 快速开始

```bash
# 1. 取 Mika 源码
git clone https://github.com/wangzan101/Mika.git && cd Mika
git apply /path/to/0001-mika-embedded-tailnet.patch

# 2. 编译 tailnet.aar（需要 Go ≥ 1.27、Android NDK、gomobile）
cp -r /path/to/tailnet ./mika-tailnet-src      # 或把本仓库的 tailnet/ 放任意位置
SRC=$PWD/mika-tailnet-src OUT=app/libs/tailnet.aar ./build-tailnet-aar.sh

# 3. 出 APK
JAVA_HOME=/usr/lib/jvm/java-17-openjdk-amd64 ./gradlew :app:assembleDebug
```

产物 `app/build/outputs/apk/debug/app-debug.apk`。

> `gomobile bind -target android/arm64,android/amd64` 同时覆盖真机与模拟器。只打 arm64 的话，任何 x86_64 模拟器上开关都是灰的。

## 使用

设置 › 高级 › 扩展与连接 › **连接电脑** › 连接方式选 **远程** › 滚到 **启用 Tailnet**：

1. `节点名` 填一个名字（默认 `mika-phone`）。
2. 打开开关 → 状态变「等待登录」。
3. 点 **打开登录链接** → 浏览器授权（登录方式跟你 tailnet 一致：Google / 微软 / GitHub / Apple / passkey）。
4. 批准后自动变「已连接：100.x.x.x」，下面给出可复制的 MCP 地址。
5. 电脑侧加 MCP 服务器：`http://100.x.x.x:8765/mcp`，Bearer 用 Mika 的访问令牌。

也可以绕过交互登录：把 `tskey-auth-…` 填进 `登录密钥` 再保存。

## 踩过的坑（都是真崩溃真调试出来的）

### 1. `panic: no safe place found to store log state` —— 点开关瞬间闪退

Tailscale 的 `logpolicy.LogsDir()` 在 `GOOS=linux` 下会依次尝试：

1. `/var/lib/tailscale` —— App 无权限
2. `os.UserCacheDir()` —— App 没有 `HOME` / `XDG_CACHE_HOME`
3. 当前目录 —— App 的 cwd 是 `/`，被代码主动跳过
4. `os.MkdirTemp("")` —— 也失败

然后它调的是 **`panic()`，不是返回 error**。Go 的 panic 穿过 gomobile 变成 `runtime.raise` → **SIGABRT**，Kotlin 侧 `runCatching` 根本接不住，整个进程直接死，连 `TailnetState.Failed` 都显示不出来。

**修法**：`TS_LOGS_DIR` 是它唯一认的环境变量开关，在 `tsnet.Server.Start()` **之前**指向 App 私有目录；`TMPDIR` 一并改。

验证：`adb logcat -d | grep -i panic` 零命中。

### 2. `tsnet.Server.Up()` 在 `NeedsLogin` 状态下阻塞到自己超时

`Start()` 里无脑调 `Up()` 会让**交互式登录这条唯一无密钥的路径彻底失效**：`AuthURL` 永远传不到 UI，用户没有任何可点的链接，只能等到 90 秒超时看一句失败。

**修法**：轮询 `LocalClient().StatusWithoutPeers()`，`Running` 且有 IP 就返回；`NeedsLogin` / `NeedsMachineAuth` / 非空 `AuthURL` 就提前返回。

### 3. 批准之后没有任何回调

tsnet 不通知 Kotlin "人已经批准了"。不轮询的话：tailnet 里明明已经有这台设备，App 里却**永远停在「等待登录」**，`BridgeToLocal` 永不执行，电脑侧一律 connection refused —— 这是最容易误判成"连不上"的一环。

**修法**：3 秒一轮、最多 10 分钟，拿到 IP 就建桥并报 `Online`。

### 4. 绝不能在等授权时重启节点

`sync()` 每次都重启会轮换状态目录里的待批 key，用户刚点的那次批准直接作废（表现是"点了批准却一直不连上"）。节点在等授权时 `sync()` 必须直接返回。

### 5. Android 上 Go 的 `net.Interfaces()` 被 SELinux 拒绝

`netlinkrib: permission denied`（tailscale#17311）。**修法**：`netmon.RegisterInterfaceGetter` 挂一个基于 libc `getifaddrs(3)` 的实现（`ifgetaddrs_android.go`）。

### 6. `max-page-size=16384` 是硬要求

NDK 27+ / Android 16 的 16 KB page 设备上，不加这个链接参数 APK 加载不了 libgojni.so。

### 7. 一个进程只能有一个 `libgojni.so`

不要再加第二个 gomobile AAR。Mika 已经带了 sherpa-onnx（静态链接 onnxruntime），配置时要小心别撞。

### 8. 模拟器的 DNS 会骗人

AVD 里 `login.tailscale.com` 被用户态 NAT 的 DNS 解析成 `192.200.0.102` 且不可达，而宿主机解析完全正常。授权页本身能渲染出来，所以这是**模拟器限制**，不是 App bug。真机不会。

## 验证记录

在 `fanqie_api35_x86_64`（API 35，x86_64）上实测：

| 步骤 | 结果 |
|---|---|
| 装双架构 APK、启动 | 正常 |
| 打开 Tailnet 开关 | 进程存活，`logcat` panic 计数 0（未修前：SIGABRT 闪退） |
| 状态流转 | 已关闭 → **等待登录**，拿到真实 AuthURL |
| 点「打开登录链接」 | Chrome 打开 `login.tailscale.com/login`，页面渲染成功 |
| 长时间停留 | 不崩、不卡死 |

未验到的部分：**批准 → 拿到 100.x → 电脑侧 curl 通**。模拟器 DNS 走不到那一步，需要真机。

## 已知限制

- `tailnet.aar` 只带 `arm64-v8a` + `x86_64`。其它 ABI 上开关置灰，其余功能不受影响。
- 仅 `arm64-v8a` 打包时 `TailnetRuntime.supported()` 必须跟着只认 arm64，否则模拟器上是个死开关。
- Debug 签名与官方 Mika 不同，**装它必须先卸载官方版**，会丢无线调试配对和无障碍授权。
- MCP token 是唯一鉴权，别把它贴到任何地方。

## 许可

`tailnet/` 下的 Go 代码是原创；它所依赖的 `tailscale.com/tsnet` 遵循 Tailscale 自己的 BSD-3-Clause。
对 Mika 的 patch 遵循 Mika 仓库本身的许可（Apache-2.0）。
