# frp-package 内核升级说明（0.66.0 → 0.72.1）

本目录是在 frp **0.72.1** 官方源码基础上，完整移植 frp-package（基于 0.66.0）全部二开能力后的产物。
模块路径保持 `github.com/david88558855/frp-package`，对外 API 兼容原有调用方。

## 一、升级基线

| 项 | 升级前 | 升级后 |
|---|---|---|
| frp 内核 | 0.66.0 | **0.72.1** |
| Go 版本 | 1.24.0 | **1.26.0** |
| quic-go | apernet fork `v0.54.1-0.20250907230547` | apernet fork `v0.65.1-0.20261109005002-2895f039137a` |
| golib | v0.5.1 | **v0.8.2** |
| yamux | hashicorp/yamux + replace | **fatedier/yamux v0.3.1**（官方已内置，无需 replace） |

## 二、移植的二开能力

### 1. BBR 拥塞控制（`pkg/congestion`）

- quic-go 换成 apernet fork（提供 `Conn.SetCongestionControl` 与 `Conn.InitialPacketSize`）。
- BBR 实现取自 hysteria 最新版，适配新 fork 的 `monotime.Time` 接口（旧版基于 `time.Time`，无法直接编译）。
- 启用点：`client/connector.go`（客户端拨号后）、`server/service.go` `HandleQUICListener`（服务端 accept 后）。
- 种子包大小取 `min(conn.InitialPacketSize(), GetInitialPacketSize(remoteAddr))`，避免 PMTU 探测时控制器看到"减小"。

### 2. 服务端限流（`server/proxy/proxy.go`）

从代理 `metadatas` 读取，解析失败一律按"不限制"处理：

| metadata | 类型 | 作用 |
|---|---|---|
| `rLimiter` | 整数（每秒次数） | TCP：连接建立速率；HTTP：请求速率 |
| `maxConn` | 整数 | TCP 最大并发连接数，0 = 不限制 |
| `ipSet` | JSON 字符串数组 | IP 白名单 |

### 3. HTTP QOS（`pkg/util/vhost`）

- `RouteConfig` 新增 `RLimiter *rate.Limiter` 字段。
- `ServeHTTP` 中在**鉴权之前**做限流，超限返回 `429`，避免未授权请求消耗配额。
- 路由不存在返回 404 —— 0.72.1 官方已内置 `writeNotFound`，无需额外 patch。

### 4. 实时流量统计

- **TCP 路径**：`joinUserConnection` 改用 `patch_io.Join`，通过 hook 按间隔增量上报；SUDP 混合编码桥接路径保持连接结束后一次性上报（该路径无法按间隔拆分）。
- **HTTP 路径**：`patch_conn.WrapStatsConn` 传增量回调 + 独立 close 回调。

### 5. 插件管理器导出（`server/service.go`）

新增 `GetPluginManager()` / `SetPluginManger()`，供 `package/frps` 注册自定义服务端插件。

### 6. `package/` 嵌入 API

`register.go`、`frpc`、`frps`、`patch_conn`、`patch_io`、`example` 全部移植。

## 三、相对原 frp-package 修正的问题

1. **HTTP 流量统计连接数错乱**：原实现把 `CloseConnection` 放在每 5 秒触发的 `statsFunc` 里，导致活跃连接数被反复扣减。现拆成 `addTrafficDelta`（增量累加）+ 独立 close 回调（只触发一次）。
2. **`package/frpc` 启动竞态**：原实现 `go func(){ err = s.svc.Run(...) }()` 后 `time.Sleep(1s)` 读 `err`，存在数据竞争且失败可能漏报。现改为 channel + `startupGrace` 窗口。
3. **`Stop()` 重复调用 panic**：`frpc`/`frps` 的 `Stop()` 均加 `sync.Once` 保护。
4. **`RefreshPlugins` 空指针**：未 `Start()` 就调用会 panic，现加 nil 检查。
5. **examples 编译不过**：原目录同包多个 `main` 且 `NewService` 返回值不匹配。现拆为 `<场景>/<角色>/main.go` 并修正签名。
6. **限流配置解析容错**：`maxConn` 负数、`ipSet` 非法 JSON 不再静默产生异常行为，统一降级为"不限制"。

## 三·五、两轮代码审查后追加修复的问题

以上是移植阶段的修复。以下是升级完成后两轮生产就绪审查发现并修掉的问题。

### 第一轮：并发与正确性

| # | 问题 | 影响 | 修复 |
|---|---|---|---|
| 1 | `patch_conn.CloseNotifyConn.Close()` 调用 `cc.Close()` 自身 | **无限递归**，栈溢出 | 改为 `cc.Conn.Close()`（官方 0.72.1 同样修过） |
| 2 | `StatsConn` 的 `totalRead`/`deltaRead`/`lastTime` 全是裸 `int64` | HTTP 场景读写由两个 goroutine 并发调用 → **数据竞争，流量丢数** | 计数器改 `atomic`，delta 读写加 `sync.Mutex` |
| 3 | `CopyBufferWithHook` 在 `writeErr` 分支直接 return | 累积的 delta 未上报，**流量少算** | 抽出 `report()`，所有返回路径都先 flush |
| 4 | `maxConn` 先 `Load()` 判断、后 `Add(1)` 占位 | TOCTOU 窗口，**并发下超限** | 改为 CAS 循环的 `acquireConnSlot()` / `releaseConnSlot()` |

### 第二轮：性能与 API 契约

| # | 问题 | 影响 | 修复 |
|---|---|---|---|
| 5 | `StatsConn.flush` 持锁调用 `statsFunc` | 回调内部还要抢 metrics 锁，**串行化 HTTP 读写关键路径** | 锁内只取 delta，回调移到锁外 |
| 6 | `Read`/`Write` 与 `Close` 竞争 | 最后一次 flush 之后才写入的增量会丢 | `closed` 检查移入锁内 |
| 7 | `frpc.Err()` 与 `Start()` 争抢同一 channel | 错误只投递一次，**被消费后永久丢失** | 改为 `mu` 保护的缓存字段，`Err() (error, bool)` 可重复读 |
| 8 | `frpc`/`frps` 的 `Start()` 无重入保护 | 重复调用会起两个 Service | 加 `started` 标志，重复调用返回错误 |
| 9 | `frps.Stop()` 无锁读 `s.svc` | 与 `Start()`/`RefreshPlugins()` 并发时竞争 | 统一用 `s.mu` 保护 |

### 审查后的验证

- **maxConn 并发严格性**：50 个连接同时发起、`maxConn=5` → 恰好 5 个通过、45 个被拒（修复前会超限）
- **流量零丢失**：单连接精确传输 6,553,600 字节 → 统计值完全一致
- **HTTP 200 并发**：全部成功，`curConns` 正确归零
- **40 秒混合压测**：TCP 12,132 次 + HTTP 18,365 次请求、1.3GB 流量，无 panic，线程/句柄数压测后无增长
- **QUIC + BBR 回归**：183MB/1.71s，状态机完整
- **嵌入 API 回归**：frps + frpc（QUIC）跑通，`Stop()` 干净退出

### 已知边界（设计上保留，非缺陷）

- `rLimiter` 的突发容量等于速率值本身 —— 沿用 frp-package 原语义
- `ipSet` 只做精确 IP 匹配，不支持 CIDR；IPv6 需写 `::1` 而非 `[::1]`
- TCP `rLimiter`/`maxConn` 在 accept 之后才判定，超限时客户端 TCP 握手已成功、由服务端主动断开 —— 这是原设计行为
- HTTP 负载均衡组（`loadBalancer.group`）下，`RLimiter` 取组内第一个注册代理的值
- `maxConn` 在插件 `NewUserConn` 之前占位，被插件拒绝的连接会短暂占用名额

## 四、适配 0.72.1 的 API 变化

| 变化点 | 0.66.0 | 0.72.1 |
|---|---|---|
| 客户端配置入口 | `ServiceOptions{ProxyCfgs, VisitorCfgs}` | `ServiceOptions{ConfigSourceAggregator}`（必填） |
| 配置补全 | `proxy.Complete(user)` / `visitor.Complete(common)` | `Complete()` 无参 |
| `Complete()` 返回值 | 无 | `error` |
| vhost 404 | 需 patch | 官方已内置 |
| vhost HTTP Server 生命周期 | 需 patch 修停止不释放 | 官方已由 `Service` 持有并释放 |
| yamux | hashicorp + replace | fatedier/yamux 直连 |

`package/frpc` 已改为通过 `source.NewConfigSource()` + `source.NewAggregator()` 装配配置。

## 五、验证结果

编译：`go build -tags noweb ./...` ✅　`go vet -tags noweb ./...` ✅

单测：`server/proxy`、`pkg/util/vhost` 全绿 ✅（`test/e2e` 需 `bin/` 下二进制，基线同样失败，与改动无关）

实测（frps + frpc 真实进程）：

| 能力 | 结果 |
|---|---|
| TCP 转发 | ✅ |
| `maxConn=2` | ✅ 第 3 个连接被拒，日志 `maximum connection limit` |
| `rLimiter=3` | ✅ 超速连接被拒，日志 `limit connection rate` |
| `ipSet` 白名单 | ✅ 非白名单 IP 被拒，日志 `not on the ip white list` |
| HTTP 转发 / 无路由 404 | ✅ 200 / 404 |
| HTTP QOS `rLimiter=2` | ✅ 第 3 个请求起返回 429 |
| TCP 实时流量 | ✅ 连接保持期间每 5s 增量上报，`curConns` 正确归零 |
| HTTP 实时流量 | ✅ 连接关闭时 `CloseConnection` 只触发一次 |
| QUIC + BBR | ✅ 状态机 STARTUP → DRAIN → PROBE_BW，87MB/2.4s 无 panic |
| `package` 嵌入 API | ✅ frps + frpc（QUIC）跑通，`Stop()` 干净退出 |
| 50 并发 `maxConn=5` | ✅ 恰好 5 通过 / 45 拒绝，不超限 |
| 单连接 6,553,600 字节 | ✅ 统计值完全一致，零丢失 |
| HTTP 200 并发 | ✅ 全部成功，`curConns` 归零 |
| 40s 混合压测 | ✅ TCP 12,132 + HTTP 18,365 次、1.3GB，无 panic，无资源泄漏 |

## 六、构建

```bash
go build -tags noweb ./...          # 无前端产物时加 noweb
go build -o bin/frps ./cmd/frps
go build -o bin/frpc ./cmd/frpc
```

需要前端时先 `make web`（生成 `web/frpc/dist`、`web/frps/dist`）。

## 七、注意事项

- 升级到 Go 1.26+ 才能编译。
- quic-go 用的是 apernet fork（hysteria 维护），升级时需同步确认 fork 是否已跟进上游版本。
- `rLimiter` 的突发容量等于速率值本身，这是沿用 frp-package 的原有语义。
- `patch_conn.WrapStatsConn` 的回调语义是**增量**（`func(deltaRead, deltaWrite int64)`），不是累计值。外部若直接调用该导出函数需注意。
- `package/frpc.Err()` 签名已改为 `(error, bool)`，第二返回值表示是否已退出。
