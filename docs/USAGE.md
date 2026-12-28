# USB-to-TCP Bridge 使用指南

## 快速开始

### 1. 作为命令行工具使用

```bash
# 构建命令行工具
cd cmd/usb-bridge
go build

# 查看设备列表
adb devices

# 启动 bridge (将 <serial> 替换为你的设备序列号)
./usb-bridge -serial <device-serial> -port 6174

# 启用详细日志 (显示协议调试信息)
./usb-bridge -serial <device-serial> -port 6174 --verbose

# 从其他机器连接
adb connect <your-ip>:6174
```

#### 命令行参数

- `-serial <serial>`: 设备序列号（必需）
- `-port <port>`: 监听端口（默认: 6174）
- `-adb-host <host>`: ADB 服务器地址（默认: 127.0.0.1）
- `-adb-port <port>`: ADB 服务器端口（默认: 5037）
- `-adb-key <path>`: 额外的 ADB 公钥文件（adbkey.pub 格式），可重复指定；签名匹配的客户端会被直接放行
- `--verbose`: 启用详细日志，显示 ADB 协议调试信息

> Bridge 默认会加载本机的 `~/.android/adbkey.pub`。这样 `adb connect` 时 ADB 客户端
> 发送的签名能被立即接受，不会出现“连接成功但提示 failed to authenticate”的情况。
> 如果 ADB 客户端在另一台机器上，请用 `-adb-key` 传入该机器的 `adbkey.pub`，
> 或通过 `Config.KnownPublicKeys` 配置。

### 2. 作为 Go 库使用

#### 简单示例

```go
package main

import (
    "log"
    "github.com/codeskyblue/go-adbkit/tcpusb"
)

func main() {
    // 创建一个简单的 bridge
    bridge := tcpusb.NewBridge("your-device-serial")
    
    // 启动 bridge (阻塞调用)
    if err := bridge.Start(); err != nil {
        log.Fatal(err)
    }
}
```

#### 自定义配置

```go
package main

import (
    "log"
    "github.com/codeskyblue/go-adbkit/tcpusb"
)

func main() {
    // 创建 bridge
    bridge := tcpusb.NewBridge("device-serial")
    
    // 配置参数
    bridge.Config.Port = 7000                // 自定义端口
    bridge.Config.ADBHost = "192.168.1.100" // 远程 ADB 服务器
    bridge.Config.ADBPort = 5037             // ADB 端口
    
    // 非阻塞启动,获取 server 实例进行控制
    server, err := bridge.StartWithServer()
    if err != nil {
        log.Fatal(err)
    }
    defer server.Close()
    
    // 你的其他代码...
    
    log.Println("Bridge is running...")
    select {} // 保持运行
}
```

#### 自定义认证

> 默认（不设置 `AuthHandler`）时，bridge 信任任意 host key，行为等同于设备已经授权过这把钥匙：`adb connect` 直接返回 `connected to`，不会出现 `failed to authenticate`。
>
> 设置 `AuthHandler` 后，bridge 会先拒绝签名、要求 host 发送公钥，再由 handler 决定是否接受。这和真实设备首次连接一样，未被接受的 key 会先看到 `failed to authenticate` / `unauthorized`。

```go
package main

import (
    "errors"
    "log"
    "github.com/codeskyblue/go-adbkit/tcpusb"
)

func main() {
    // 自定义认证处理器
    authHandler := func(publicKey []byte) error {
        // 实现你的认证逻辑
        log.Printf("Device attempting to connect with key: %x", publicKey[:20])
        
        // 例如:检查公钥是否在白名单中
        if isAuthorized(publicKey) {
            return nil  // 接受连接
        }
        return errors.New("unauthorized device")  // 拒绝连接
    }
    
    bridge := tcpusb.NewBridge("device-serial")
    bridge.Config.AuthHandler = authHandler
    
    bridge.Start()
}

func isAuthorized(publicKey []byte) bool {
    // 你的验证逻辑
    return true
}
```

#### 多设备 Bridge

```go
package main

import (
    "log"
    "github.com/codeskyblue/go-adbkit/tcpusb"
)

func main() {
    devices := []string{"device1-serial", "device2-serial", "device3-serial"}
    
    // 为每个设备创建一个 bridge
    for i, serial := range devices {
        bridge := tcpusb.NewBridge(serial)
        bridge.Config.Port = 6174 + i  // 为不同设备分配不同端口
        
        go func(b *tcpusb.Bridge, s string) {
            log.Printf("Starting bridge for device %s on port %d", s, b.Config.Port)
            if err := b.Start(); err != nil {
                log.Printf("Bridge error for %s: %v", s, err)
            }
        }(bridge, serial)
        
        port++
    }
    
    // 保持主进程运行
    select {}
}
```

## API 文档

### Bridge 配置

`Bridge` 的配置通过 `Config` 结构体设置（`bridge.Config.xxx = ...`），`NewBridge` 会自动填入 `DefaultConfig()` 的默认值：

| 字段 | 说明 | 默认值 |
|------|------|--------|
| `Port int` | TCP 监听端口 | 6174 |
| `ADBHost string` | ADB 服务器地址 | `"127.0.0.1"` |
| `ADBPort int` | ADB 服务器端口 | 5037 |
| `AuthHandler AuthHandler` | 自定义认证处理器 | `nil`（接受所有客户端） |
| `KnownPublicKeys []string` | 预授权公钥（adbkey.pub 格式），签名匹配时直接放行 | 本机 `~/.android/adbkey.pub` |
| `ConsolePort int` | 模拟器控制台端口；正数覆盖自动推导，负数禁用 `emu` 拦截 | `0`：从 `emulator-<port>` 序列号推导；无法推导时不拦截 |
| `ConsoleHost string` | 拦截 `emu` 命令时连接的模拟器控制台地址 | 空字符串，使用 `127.0.0.1` |
| `EmulatorAuthTokenPath string` | 模拟器控制台认证令牌文件路径；文件不存在时不发送认证命令 | 空字符串，使用 `~/.emulator_console_auth_token` |

`KnownPublicKeys` 为 `nil` 时自动加载本机 ADB 公钥；显式设置为空切片可禁用该行为。
通过 `AuthHandler` 接受的公钥会被记住，后续连接可直接用签名认证。

`emu` 拦截默认行为：当序列号为 `emulator-<port>` 且 `ADBHost` 是本机回环地址时，Bridge 会自动拦截
`shell:`、`shell,v2,...:` 和 `exec:` 中以 `emu` 开头的命令，转发到 `127.0.0.1:<port>` 的模拟器控制台
（使用 `EmulatorAuthTokenPath` 指定的令牌）。把 `ConsolePort` 设为负数（如 `-1`）可完全禁用该自动拦截。
当 `ADBHost` 指向远程 ADB 服务器时不会自动启用拦截，也不会隐式发送本机令牌；如需连接远程控制台，
请同时显式设置 `ConsoleHost`（以及需要时的 `ConsolePort`、`EmulatorAuthTokenPath`）。

`AuthHandler` 为 `nil`（默认）时不校验签名，直接接受首次连接，`adb connect` 立即返回成功。
设置 `AuthHandler` 后进入严格模式：未知公钥第一次连接仍需要走一次公钥交换，
通过处理器接受后会被记住，之后连接直接用签名认证。

### Bridge 方法

#### `NewBridge(serial string) *Bridge`
创建一个新的 bridge 实例，使用 `DefaultConfig()` 作为初始配置。

**参数:**
- `serial`: 设备序列号

**返回:**
- `*Bridge`: Bridge 实例

#### `Start() error`
启动 bridge 服务器(阻塞调用)。

**返回:**
- `error`: 错误信息

#### `StartWithServer() (*Server, error)`
启动 bridge 并返回 server 实例(非阻塞)。

**返回:**
- `*Server`: Server 实例,可用于控制
- `error`: 错误信息

### Server 方法

#### `Close() error`
关闭服务器和所有连接。

**返回:**
- `error`: 错误信息

#### `Serve(listener net.Listener) error`
在已有 listener 上提供服务(阻塞调用),便于自行控制监听地址或做测试。

#### `SetSerial(serial string)`
设置 CNXN banner 中使用的设备序列号,避免启动时查询 adb server。

### Server 调优

需要调节超时、明确指定 serial 或配置自定义 shell 拦截器时,可以直接创建 `Server`:

```go
interceptor := tcpusb.NewShellInterceptor()
interceptor.Register("greet", func(ctx context.Context, args string, out *tcpusb.ShellOutput) error {
    _, err := out.Write([]byte("hello " + args + "\n"))
    return err
})

server := tcpusb.NewServerWithOptions(device, authHandler, tcpusb.ServerOptions{
    Serial:           "device-serial",
    HandshakeTimeout: 10 * time.Second,
    WriteTimeout:     30 * time.Second,
    KeepAlivePeriod:  30 * time.Second,
    ShellInterceptor: interceptor,
})
```

| 选项 | 说明 | 默认值 |
|------|------|--------|
| `Serial` | CNXN banner 中的设备序列号;为空时启动时查询一次 adb server | 自动查询 |
| `HandshakeTimeout` | 客户端完成 CNXN/AUTH 握手的时限 | 10s |
| `WriteTimeout` | 单次写给客户端的超时 | 30s |
| `KeepAlivePeriod` | TCP keepalive 周期,用于发现半开连接 | 30s |
| `MaxPayload` | 协商并广告给客户端的包载荷上限，同时限制 bridge→client 的转发块大小；低于 4096 按 4096 处理，0 表示 1 MiB（客户端越界包仍按 1 MiB 上限接收） | 1 MiB |
| `ShellInterceptor` | 本地处理匹配的 `shell:`、`shell,v2,...:` 和 `exec:` 命令；未匹配命令仍转发到设备 | `nil`，全部转发到设备 |

`ShellHandler` 收到的 `args` 是命令名之后的原始命令行，保留客户端发送的引号和反斜杠，
由处理函数决定如何序列化。`Bridge` 在启用模拟器控制台时自动注册 `emu` 处理器；自定义处理器可通过上面的
`ServerOptions.ShellInterceptor` 配置（或用 `NewEmuConsoleHandler` / `NewShellInterceptor` 自行组装）。

行为说明:

- 握手超时或写超时会主动断开连接,避免半开连接长期占用资源;正常空闲的 ADB 连接不会被主动回收。
- 底层设备(`host:transport:<serial>`)不可用时,先给客户端回 `CLSE` 再关闭整条连接,远端可以 `adb disconnect` 后干净重连,不会卡在 `offline`。
- 单个 service 的失败(设备返回 FAIL、写失败、重复/迟到包)只关闭该 service,不影响同一连接上的其他 service。

#### `Addr() net.Addr`
返回监听地址。

**返回:**
- `net.Addr`: 监听地址

## 使用场景

### 1. 远程开发
通过网络访问 USB 连接的 Android 设备进行远程开发和测试。

```bash
# 在有设备的机器上
./usb-bridge -serial device-serial -port 6174

# 在开发机器上
adb connect <server-ip>:6174
adb shell
```

### 2. CI/CD 集成
将物理设备集成到 CI/CD 流程中。

```go
// 在 CI 服务器上
server, err := bridge.StartWithServer()
if err != nil {
    log.Fatal(err)
}

// 运行测试
runTests()

// 清理
server.Close()
```

### 3. 设备农场
创建设备农场,在不同端口暴露多个设备。

```go
devices := []string{"device1", "device2", "device3"}
port := 6174

for _, serial := range devices {
    bridge := tcpusb.NewBridge(serial, 
        tcpusb.WithPort(port),
    )
    go bridge.Start()
    port++
}
```

## 故障排除

### Bridge 无法启动
- 确保 ADB 服务器正在运行: `adb start-server`
- 检查端口是否被占用: `lsof -i :<port>`

### 无法从远程机器连接
- 确保防火墙允许 bridge 端口的连接
- 验证设备序列号是否正确: `adb devices`

### 设备未授权
- 接受 Android 设备上的授权提示
- 或实现自定义认证处理器自动接受

### `adb connect` 提示 `failed to authenticate to ...`，但设备已连接
- **默认配置（`AuthHandler == nil`）**：bridge 直接接受首次签名，不会出现该提示。
- **设置了自定义 `AuthHandler`**：未知公钥的第一次连接仍会出现一次该提示。这是 ADB 客户端
  自身的行为：它在回退发送公钥时就把传输标记为未授权，`adb connect` 随即返回失败，
  之后才轮到 bridge 的认证处理器决定是否接受。真机通过 TCP 首次连接（主机公钥未被设备
  记录）时行为相同；USB 首次连接没有 `adb connect` 这条命令，所以看不到该提示。
- 想消除严格模式下的首次提示，提前让 bridge 认识客户端公钥即可：
  - 默认读取运行 bridge 的机器的 `~/.android/adbkey.pub`
  - ADB 客户端在另一台机器时，用 `-adb-key <path>` 传入该机器的 `adbkey.pub`
  - 或通过 `Config.KnownPublicKeys` 配置同样的公钥

匹配到已知公钥后，`adb connect` 直接返回 `connected to ...`。

## 架构说明

实现遵循 ADB 协议规范:

```
TCP 客户端 (adb) <-> Socket <-> Service <-> ADB 服务器 <-> USB 设备
```

1. **Packet Layer**: 处理 ADB 协议数据包 (SYNC, CNXN, OPEN, OKAY, WRTE, CLSE, AUTH)
2. **Socket Layer**: 管理客户端连接和认证
3. **Service Layer**: 在 TCP 客户端和 USB 设备之间转发数据
4. **Server Layer**: 接受 TCP 连接并创建 socket 处理器

## 性能提示

1. **高延迟链路吞吐**: ADB 是停等式流控，每发送一个 `WRTE` 都要等待对端 `OKAY`，因此单连接吞吐
   约为 `maxPayload / RTT`。bridge 按客户端广告值协商 `maxPayload`（最高 1 MiB，旧版本上限定为
   65535 字节），并按需把设备→客户端的读缓冲从 64 KiB 增长到该上限。本机用单向 25ms 的延迟代理
   模拟高延迟链路（实际往返约 80–100ms）时，1.39MB 的 `adb pull` 从约 1.8s 降到约 0.5s；
   远程实测旧版约 2.6s。
2. **限制单服务内存**: 默认上限为 1 MiB，一个正在传输的服务峰值占用约 2 MiB（读缓冲 + 待发送
   数据包）。内存敏感时可设置 `ServerOptions.MaxPayload`（例如 65535）换回较小的缓冲，代价是
   高延迟链路上需要更多往返。该选项限制 bridge→client 的转发块大小，不校验客户端发来的越界包
   （仍按协议上限 1 MiB 接收）。
3. **交互延迟**: 大块转发占用整条连接的写锁，同一连接上的其他 service 可能短暂排队；更在意
   交互延迟时可降低 `ServerOptions.MaxPayload`。
4. **并发连接**: 服务器可以处理多个并发连接
5. **网络延迟**: 高延迟网络上单连接吞吐仍受 RTT 限制，ADB 协议本身没有批量确认机制

## 安全建议

1. **使用自定义认证**: 在生产环境中实现适当的认证
2. **防火墙规则**: 限制对 bridge 端口的访问
3. **加密通信**: 考虑使用 VPN 或 SSH 隧道加密通信

## 示例代码

更多示例请参考 `examples/` 目录。
