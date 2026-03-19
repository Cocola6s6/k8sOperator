# Istio 路由方案详解

本文档对比两种基于 Istio 实现"按请求头路由到不同版本"的方案，帮助理解它们的请求流向、核心差异和适用场景。

## 场景说明

```
master (default): service-a + service-b
dev1:             service-b（只修改了 B）

请求带 header   → 路由到对应版本的 service-b
请求不带 header → 路由到 master 版本的 service-b（兜底）
```

### 选型小结（一句话）

- **Sidecar**：贵，但稳定可控  
- **Ambient**：便宜，但容易乱  

下文分别说明两种方案的请求流向、优缺点，以及「贵/稳」与「便宜/乱」的具体含义。

---

## 方案一：Istio Sidecar + VirtualService（本项目）

### 核心思路

- Istio 以 **Sidecar 模式**运行：每个 Pod 内注入一个 Envoy 代理
- 路由规则用 **Istio VirtualService** 表达
- 匹配请求头 `x-version`，所有版本的路由规则集中在一个 VirtualService 对象中
- Operator 为 `default: true` 的版本自动创建统一入口 Service（如 `service-b`）

### 请求流向

```
┌─────────────────────────────────────────────────────────┐
│  Pod A 内部发起调用                                       │
│  wget http://service-b                                   │
│  Header: x-version: dev1  （可选）                        │
└────────────────────────┬────────────────────────────────┘
                         │
                         │ ① 请求还没到 K8s Service
                         │    先被 Pod A 内的 Envoy sidecar 拦截
                         ▼
┌─────────────────────────────────────────────────────────┐
│  Envoy Sidecar（Pod A 内部）                              │
│                                                          │
│  Envoy 发现目标是 service-b，去读对应的路由规则：           │
│  → 找到 VirtualService: service-b-routing                │
│  → 检查请求的 x-version header                            │
│                                                          │
│  ┌────────────────────────────────────────────────────┐  │
│  │ VirtualService: service-b-routing                  │  │
│  │ hosts: [service-b]                                 │  │
│  │                                                    │  │
│  │ Rule 1: x-version == "master" → service-b-master   │  │
│  │ Rule 2: x-version == "dev1"  → service-b-dev1     │  │
│  │ Rule 3: 无 match（兜底）      → service-b-master   │  │
│  └────────────────────────────────────────────────────┘  │
│                                                          │
│  路由决策在这里完成，Envoy 直接把请求发到目标 Pod           │
│  （K8s 入口 Service service-b 只是提供了 DNS 名）          │
└───────────┬─────────────────────────┬───────────────────┘
            │                         │
   x-version: dev1              无 header / 不匹配
            │                         │
            ▼                         ▼
┌───────────────────────┐  ┌───────────────────────┐
│ Service:              │  │ Service:              │
│ service-b-dev1        │  │ service-b-master      │
│      ↓                │  │      ↓                │
│ Deployment Pod        │  │ Deployment Pod        │
│ (dev1 版本)           │  │ (master 版本)         │
└───────────────────────┘  └───────────────────────┘
```

### 关键点

1. **Envoy 在 Service 之前做路由决策**：请求发出后，还没经过 K8s Service 的 kube-proxy 负载均衡，就被发送方 Pod 内的 Envoy 拦截了。Envoy 读取 VirtualService 规则，直接选定目标 Pod IP 发送。
2. **入口 Service（service-b）的作用**：仅提供 DNS 名让 Envoy 能匹配到 VirtualService 的 `hosts` 字段。实际路由不经过它的 kube-proxy 转发。
3. **集中式路由**：一个 service 的所有版本路由（master、dev1、dev2...）都在同一个 VirtualService 对象里，顺序可控。

### 没有 Istio 时的对比

```
┌─────────────────────────────────────────────────────────┐
│  Pod A 内部发起调用                                       │
│  wget http://service-b-dev1                              │
│  （必须硬编码版本化的服务名，无法统一入口）                   │
└────────────────────────┬────────────────────────────────┘
                         │
                         │ ① DNS 解析 service-b-dev1
                         ▼
┌─────────────────────────────────────────────────────────┐
│  K8s Service: service-b-dev1                             │
│  kube-proxy 按 selector 负载均衡到 Pod                    │
│  （没有 header 路由能力，只能按服务名区分）                  │
└────────────────────────┬────────────────────────────────┘
                         │
                         ▼
┌─────────────────────────────────────────────────────────┐
│  Deployment Pod (dev1 版本)                               │
└─────────────────────────────────────────────────────────┘

问题：调用方必须知道目标版本并拼出服务名（service-b-dev1），
      无法做到"统一入口 + header 自动路由"。
```

---

## 方案二：Istio Ambient/Waypoint + Gateway API HTTPRoute（gydev-ci-opertor）

### 核心思路

- Istio 以 **Ambient 模式**运行：Pod 内不注入 sidecar，由命名空间级的 **Waypoint 代理**处理 L7 路由
- 路由规则用 **Gateway API HTTPRoute** 表达
- 匹配请求头 `Version-Tag`，每个非 main 版本各自一个独立的 HTTPRoute 对象
- main version 的 Service 名 = app 名（无版本后缀），天然就是统一入口

### 请求流向

```
┌─────────────────────────────────────────────────────────┐
│  Pod A 内部发起调用                                       │
│  wget http://service-b                                   │
│  Header: Version-Tag: dev1  （可选）                      │
└────────────────────────┬────────────────────────────────┘
                         │
                         │ ① 请求离开 Pod A
                         │    Pod 内没有 sidecar，请求直接出去
                         │    但被命名空间级的 ztunnel 捕获
                         ▼
┌─────────────────────────────────────────────────────────┐
│  ztunnel（节点级透明代理）                                 │
│  做 L4 mTLS 加密，然后转发给 Waypoint                     │
└────────────────────────┬────────────────────────────────┘
                         │
                         │ ② 转给 Waypoint 做 L7 路由
                         ▼
┌─────────────────────────────────────────────────────────┐
│  Waypoint 代理（命名空间级，独立 Pod）                     │
│                                                          │
│  Waypoint 发现目标是 service-b，去读绑定在它上面的路由规则：│
│  → 找到 HTTPRoute: service-b-dev1                        │
│  →   ParentRef: Service/service-b                        │
│  → 检查请求的 Version-Tag header                          │
│                                                          │
│  ┌────────────────────────────────────────────────────┐  │
│  │ HTTPRoute: service-b-dev1                          │  │
│  │ ParentRef: Service/service-b (绑在 main service)   │  │
│  │                                                    │  │
│  │ Rule 1: Version-Tag == "dev1"                      │  │
│  │         → backend: service-b-dev1                  │  │
│  │ Rule 2: 无 Matches（兜底）                          │  │
│  │         → backend: service-b（main）               │  │
│  └────────────────────────────────────────────────────┘  │
│                                                          │
│  路由决策在 Waypoint 完成，转发到目标 Pod                   │
└───────────┬─────────────────────────┬───────────────────┘
            │                         │
  Version-Tag: dev1             无 header / 不匹配
            │                         │
            ▼                         ▼
┌───────────────────────┐  ┌───────────────────────┐
│ Service:              │  │ Service:              │
│ service-b-dev1        │  │ service-b             │
│      ↓                │  │ (main version)        │
│ Deployment Pod        │  │      ↓                │
│ (dev1 版本)           │  │ Deployment Pod        │
└───────────────────────┘  │ (master 版本)         │
                           └───────────────────────┘
```

### 关键点

1. **Pod 内无 sidecar**：与 Sidecar 模式不同，Pod 里只有业务容器（READY 显示 1/1 而不是 2/2），资源开销更小。
2. **ztunnel + Waypoint 两层**：ztunnel 在节点级做 L4 透明代理（mTLS），Waypoint 在命名空间级做 L7 路由（读 HTTPRoute）。
3. **分散式路由**：每个非 main 版本各自创建一个 HTTPRoute，由 Gateway API 的合并语义决定最终匹配。
4. **main service 天然是入口**：main version 的 Service 名就是 app 名（无版本后缀），HTTPRoute 通过 `ParentRef` 绑定在它上面。

### 没有 Istio 时的对比

与方案一相同：没有 Istio 就没有 L7 路由能力，调用方必须硬编码版本化服务名，无法做到统一入口 + header 自动路由。

---

## 方案对比

| 维度 | 方案一：Sidecar + VirtualService | 方案二：Ambient/Waypoint + HTTPRoute |
|------|--------------------------------|--------------------------------------|
| **Header 名** | `x-version` | `Version-Tag` |
| **路由资源** | Istio `VirtualService` | Gateway API `HTTPRoute` |
| **代理位置** | 每个 Pod 内（sidecar） | 命名空间级独立 Pod（waypoint） |
| **路由决策点** | 发送方 Pod 内的 Envoy | 命名空间的 Waypoint 代理 |
| **Pod 容器数** | 2/2（应用 + envoy） | 1/1（仅应用） |
| **路由组织** | 集中式：一个 service 一个 VS，包含所有版本路由 | 分散式：每个非 main 版本各自一个 HTTPRoute |
| **统一入口** | Operator 为 default 版本自动创建入口 Service | main version 的 Service 名 = app 名，天然是入口 |
| **兜底规则** | VS 末尾无 match 的 catch-all route | HTTPRoute 里第二条无 Matches 的 rule → main |
| **路由语义** | 完全一致 | 完全一致 |

## 优缺点

### 方案一：Sidecar + VirtualService

**优点：**
- 路由决策在发送方 Pod 内完成，延迟最低（不需要额外网络跳转）
- 所有版本路由集中在一个 VirtualService 对象里，顺序可控，不会出现多个路由对象的优先级合并问题
- Istio VirtualService 生态成熟，文档丰富，调试工具完善（`istioctl analyze`、`proxy-config` 等）
- 每个 Pod 有独立的 Envoy，故障隔离性好

**缺点：**
- 每个 Pod 注入 sidecar，内存和 CPU 开销大（每个 Envoy 约 50-100MB 内存）
- Pod 启动慢（需要等 sidecar 就绪）
- VirtualService 是 Istio 专有 CRD，不是 K8s 标准 API，绑定了 Istio 生态

**每个 Pod 都注入 Sidecar 会导致什么问题？（“贵”的具体表现）**

| 问题类型 | 表现 |
|----------|------|
| **资源成本** | 每个 Pod 多一个 Envoy 容器，通常多占约 50–100MB 内存及一定 CPU；集群规模大时（例如 100 个业务 Pod ≈ 多 100 个 Envoy）整体多出数 GB 内存，节点更容易被打满，需更多节点或更大规格；小规格业务 Pod 尤其吃亏（业务只要 64MB，Sidecar 再占 80MB，request/limit 都要抬高）。 |
| **启动与就绪变慢** | Pod 必须等“应用 + Envoy”两个容器都 Ready 才算就绪；Sidecar 拉配置、建连接若慢或失败，会拖累整个 Pod，滚动发布、扩容会变慢，部署/恢复时间变长。 |
| **扩缩容与调度压力** | HPA 按 Pod 数扩容时，实际资源涨得比“只算业务”更多，容易低估容量；每个 Pod 的 request 都带 Envoy 那份，大集群下调度碎片化更明显，Bin packing 更难。 |
| **运维与故障面** | 每个 Pod 都是“双进程”（应用 + Envoy），应用正常、Sidecar 挂掉也会导致 Pod 异常，故障排查要区分是应用还是 Envoy；升级 Envoy 通常要重建 Pod、全集群滚动，影响面大；控制面要向每个 Envoy 下发配置，连接数和推送量随 Pod 数线性增。 |

代价总结：**资源贵、启动慢、扩缩容/调度压力大、运维和故障面翻倍**；换来的是**路由与重试等行为在本地完成、单 Pod 故障不拖累他人、规则顺序确定易推理**（即“稳定可控”）。

### 方案二：Ambient/Waypoint + HTTPRoute

**优点：**
- Pod 内无 sidecar，资源开销小，启动快
- 使用 Gateway API `HTTPRoute`，是 K8s 标准 API，不绑定特定网关实现
- Waypoint 是命名空间级共享代理，整体资源消耗更可控
- 路由规则（HTTPRoute）与具体网关实现解耦，未来可以切换到其他支持 Gateway API 的方案

**缺点：**
- Ambient 模式相对较新（Istio 1.22+ GA），社区经验和调试工具不如 Sidecar 模式成熟
- 多跳路径（Pod → ztunnel → Waypoint → 目标 Pod），比 Sidecar 模式多一次网络跳转
- 分散式路由（每个版本一个 HTTPRoute），多个 HTTPRoute 的优先级合并依赖实现，可预测性不如集中式
- Waypoint 是共享代理，一个 Waypoint 故障影响整个命名空间

**“便宜但容易乱”的具体含义**

| 方面 | 说明 |
|------|------|
| **便宜** | Pod 内无 sidecar，资源与启动成本低；Waypoint 命名空间级共享，整体资源更省。 |
| **容易乱** | 同一 service 的路由拆在多个 HTTPRoute 中，由实现合并，缺乏全局顺序与冲突控制，行为依赖实现、难预测；Waypoint 共享则一个故障影响整个命名空间，故障域更大。详见下文「方案二的潜在问题」。 |

---

## 方案二的潜在问题：分散式 HTTPRoute 兜底规则重复

### 问题描述

方案二中，每个非 main 版本的 Service 都会创建一个独立的 HTTPRoute，每个 HTTPRoute 里都包含两条规则：

```
HTTPRoute: service-b-dev1
  Rule 1: Version-Tag == "dev1"  → service-b-dev1    （header 匹配）
  Rule 2: 无 Matches             → service-b          （兜底）

HTTPRoute: service-b-dev2
  Rule 1: Version-Tag == "dev2"  → service-b-dev2    （header 匹配）
  Rule 2: 无 Matches             → service-b          （兜底）
```

header 匹配规则不会冲突（每个匹配不同的 header 值）。但兜底规则（Rule 2）出现了重复：两个 HTTPRoute 都声明了"无条件匹配 → 转到 service-b"。

### 当前是否有问题？

**当前不会出错**，因为所有 HTTPRoute 的兜底都指向同一个后端（main service），无论 Gateway API 实现选中哪条兜底规则，结果都一样。

### 什么时候会出问题？

如果有人（手动或代码 bug）创建了一个兜底指向不同后端的 HTTPRoute：

```
HTTPRoute: service-b-dev3         （错误配置）
  Rule 1: Version-Tag == "dev3"  → service-b-dev3
  Rule 2: 无 Matches             → service-b-dev3    ← 兜底指向了 dev3 而不是 main
```

此时一个不带 header 的请求进来，三个 HTTPRoute 的兜底规则都能匹配：
- `service-b-dev1` 的兜底 → service-b（main）
- `service-b-dev2` 的兜底 → service-b（main）
- `service-b-dev3` 的兜底 → service-b-dev3（错误）

最终走哪条取决于 Gateway API 实现的优先级合并策略（通常按名称字典序或创建时间），行为不确定。

### 方案一为什么不存在这个问题？

方案一（VirtualService）所有版本路由集中在一个对象里，兜底规则全局唯一且由代码保证放在末尾：

```
VirtualService: service-b-routing （唯一一个对象）
  Rule 1: x-version == "master"  → service-b-master
  Rule 2: x-version == "dev1"    → service-b-dev1
  Rule 3: x-version == "dev2"    → service-b-dev2
  Rule 4: 无 match（兜底，唯一）   → service-b-master
```

不存在多对象合并问题，兜底只有一条，顺序由代码控制。

### 总结

| | 方案一（集中式 VirtualService） | 方案二（分散式 HTTPRoute） |
|---|---|---|
| header 匹配冲突 | 不会 | 不会 |
| 兜底规则重复 | 不会（全局唯一） | 会重复，当前指向相同后端所以结果等价 |
| 错误配置风险 | 低（单对象，兜底由代码保证唯一） | 中（多对象各自声明兜底，依赖实现合并语义） |
| 可预测性 | 高 | 中 |

### 根本原因与改进方向

方案二的问题不在于 HTTPRoute 本身，而在于：

- **同一个 service 的路由规则被拆散在多个 HTTPRoute 中**（每个非 main 版本一个）。
- 这些 HTTPRoute 会由 **Gateway API 的实现（如 Istio Gateway Controller）合并**成最终路由配置。
- 合并过程 **缺乏规范层面的全局顺序和冲突控制**，多条规则（尤其多条兜底）并存时，最终选中哪条依赖实现策略，**路由行为不可预测**。

因此，若采用 Gateway API 又希望行为可预测，应 **在控制面做集中式路由**：

- 引入 **自定义 CRD**（例如 ServiceRelease，或按“服务 + 多版本”聚合的 CRD），由 **单一 Controller** 聚合该 service 的 **所有版本信息**。
- Controller 为 **每个逻辑 service 只生成一个 HTTPRoute**，在该 HTTPRoute 内显式排列所有版本的匹配规则和唯一兜底，顺序由 CRD/Controller 控制。
- 这样路由规则在控制面是 **集中且确定的**，不依赖多对象合并语义。

本项目的 **BranchEnvironment + VirtualService** 即为此思路：一个 CRD 聚合多版本，只生成一个 VirtualService。若改用 Gateway API，等价做法是同一套 CRD/Controller 改为 **只生成唯一的 HTTPRoute**，而非每个版本各自一个 HTTPRoute。

---

## 名词与参考文档

文档中出现的术语，可参考以下官方或权威文档进一步了解：

| 名词 | 简要说明 | 参考链接 |
|------|----------|----------|
| **Istio** | 服务网格，提供流量管理、可观测性与安全等能力 | [Istio 官方文档](https://istio.io/latest/docs/) |
| **Sidecar** | 与业务容器同 Pod 部署的代理（如 Envoy），在 Pod 内拦截流量 | [Istio - Sidecar 模式](https://istio.io/latest/docs/concepts/traffic-management/#sidecar-model)、[Sidecar 注入](https://istio.io/latest/docs/setup/additional-setup/sidecar-injection/) |
| **Ambient** | Istio 的“无 Sidecar”模式，用 ztunnel + Waypoint 在节点/命名空间层处理流量 | [Istio Ambient 模式](https://istio.io/latest/docs/concepts/ambient/) |
| **Envoy** | 高性能代理，Istio 的数据面实现，常以 Sidecar 或 Waypoint 形式运行 | [Envoy 官方](https://www.envoyproxy.io/docs)、[Istio 与 Envoy](https://istio.io/latest/docs/concepts/traffic-management/#envoy) |
| **VirtualService** | Istio 自定义资源，用于定义路由、重试、超时等 L7 规则 | [Istio VirtualService](https://istio.io/latest/docs/reference/config/networking/virtual-service/) |
| **Gateway API** | Kubernetes 官方推荐的网关/路由 API 标准，与具体实现解耦 | [Gateway API 官网](https://gateway-api.sigs.k8s.io/)、[API 参考](https://gateway-api.sigs.k8s.io/reference/spec/) |
| **HTTPRoute** | Gateway API 中的 HTTP 路由资源，用于按路径、Header 等匹配并转发 | [Gateway API - HTTPRoute](https://gateway-api.sigs.k8s.io/api-types/httproute/) |
| **Waypoint** | Ambient 模式下命名空间级的 L7 代理，负责读取 HTTPRoute 等做路由 | [Istio - Waypoint 代理](https://istio.io/latest/docs/concepts/ambient/#waypoint-proxy) |
| **ztunnel** | Ambient 模式下节点级 L4 代理，负责 mTLS 等，将 L7 流量转给 Waypoint | [Istio - ztunnel](https://istio.io/latest/docs/concepts/ambient/#ztunnel) |
| **CRD** | Kubernetes 自定义资源定义，用于扩展 API | [Kubernetes - 扩展 API](https://kubernetes.io/docs/concepts/extend-kubernetes/api-extension/custom-resources/) |
