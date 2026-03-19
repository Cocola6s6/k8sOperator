# 部署操作手册

以下每一步都是实际执行的原始命令，不做任何封装。所有资源统一部署在 `operater` 命名空间中。

## 前置条件

- Go 1.23+
- Docker
- kubectl
- 一个 K8s 集群（本项目使用 minikube）
- Istio（用于 VirtualService header-based 路由，第 4.5 步安装）

## 第 0 步：初始化 / 环境重置

如果你之前部署过本项目，或者想从零开始，先执行以下命令清理所有残留资源：

```bash
# 删除所有 BranchEnvironment CR（如果 CRD 还存在的话）
kubectl delete branchenvironments --all -n operater 2>/dev/null

# 卸载 Operator（Deployment + ServiceAccount）
kubectl delete -f config/manager/manager.yaml 2>/dev/null

# 删除 RBAC 权限（ClusterRole + ClusterRoleBinding）
kubectl delete -f config/rbac/role.yaml 2>/dev/null

# 删除 CRD（BranchEnvironment 资源类型定义）
kubectl delete -f config/crd/bases/multienv.example.com_branchenvironments.yaml 2>/dev/null

# 删除命名空间（会清除其中所有剩余资源）
kubectl delete ns operater 2>/dev/null

# （可选）卸载 Istio
istioctl uninstall --purge -y 2>/dev/null
kubectl delete ns istio-system 2>/dev/null
```

验证已清理干净：

```bash
kubectl get ns operater 2>&1
# 预期输出: namespaces "operater" not found

kubectl get crd branchenvironments.multienv.example.com 2>&1
# 预期输出: ... not found

kubectl get clusterrole multienv-operator-manager-role 2>&1
# 预期输出: ... not found
```

全部显示 `not found` 即为干净的初始状态，可以继续下面的步骤。

## 第 1 步：注册 CRD

向 K8s 集群注册 `BranchEnvironment` 这个自定义资源类型，让集群认识它。

```bash
kubectl apply -f config/crd/bases/multienv.example.com_branchenvironments.yaml
```

执行后验证：

```bash
# 应该能看到 branchenvironments 这个资源类型
kubectl api-resources | grep branchenvironment
```

## 第 2 步：创建 RBAC 权限

K8s 中 Pod 默认几乎没有任何权限。Operator 需要创建 Deployment、Service 等资源，必须显式授权。

```bash
kubectl apply -f config/rbac/role.yaml
```

这会创建两个东西，它们组成一条授权链路：

```
ClusterRole（定义权限：能操作哪些资源）
    ↓ ClusterRoleBinding 绑定
ServiceAccount（身份：multienv-operator-controller-manager）
    ↓ Pod 的 serviceAccountName 引用（见 manager.yaml）
Pod（Operator 进程，用这个身份向 API Server 发请求）
```

- `ClusterRole/multienv-operator-manager-role` — 定义权限清单：允许操作 BranchEnvironment CR、Deployment、Service、VirtualService、Leases（选主）等
- `ClusterRoleBinding` — 把上面的权限绑定到 `operater` 命名空间的 `multienv-operator-controller-manager` ServiceAccount

ServiceAccount 是 Pod 的"身份证"，不是 Pod 本身。后续第 4 步部署的 Operator Pod 通过 `serviceAccountName` 字段引用这个身份，从而获得权限。如果缺少这一步，Operator 所有对 API Server 的操作都会被拒绝（`forbidden`）。

## 第 3 步：构建并推送 Operator Docker 镜像

将 Operator 代码打包成 Docker 镜像，推送到 Docker Hub，这样集群可以从远程拉取。

```bash
# 登录 Docker Hub（首次需要输入密码）
docker login

# 构建镜像（在项目根目录执行）
docker build -t cocola6s6/multienv-operator:latest .

# 推送到 Docker Hub
docker push cocola6s6/multienv-operator:latest
```

推送成功后可以在 https://hub.docker.com 上看到你的镜像。

后续第 4 步部署时，K8s 集群会自动从 Docker Hub 拉取这个镜像（`manager.yaml` 中已设置 `imagePullPolicy: Always`）。

## 第 4 步：部署 Operator 到集群

将 Operator 作为 Pod 部署到 `operater` 命名空间。

```bash
kubectl apply -f config/manager/manager.yaml
```

这会创建：
- `Namespace/operater`
- `ServiceAccount/multienv-operator-controller-manager`
- `Deployment/multienv-operator-controller-manager` — Operator 本身

执行后验证：

```bash
# 确认 Operator Pod 处于 Running 状态
kubectl get pods -n operater

# 查看 Operator 日志，确认 "Starting workers" 字样出现
kubectl logs -n operater deployment/multienv-operator-controller-manager
```

## 第 4.5 步：安装 Istio 并启用 sidecar 注入

Istio 是实现 header-based 路由的核心。它在每个 Pod 旁注入 Envoy sidecar 代理，拦截所有进出流量，根据 VirtualService 规则路由。

### 安装 Istio

```bash
# 下载 istioctl
curl -L https://istio.io/downloadIstio | ISTIO_VERSION=1.24.2 sh -
export PATH="$PWD/istio-1.24.2/bin:$PATH"

# 安装到集群（minimal profile 只装核心 istiod）
istioctl install --set profile=minimal -y
```

验证安装：

```bash
kubectl get pods -n istio-system
# 预期: istiod-xxx 处于 Running 状态
```

### 启用 operater 命名空间的 sidecar 自动注入

```bash
kubectl label namespace operater istio-injection=enabled --overwrite
```

给命名空间打上 `istio-injection=enabled` 标签后，该命名空间中新创建的 Pod 会自动注入 Envoy sidecar。

如果 Operator 已部署，需要重启所有 Pod 让它们注入 sidecar：

```bash
kubectl rollout restart deployment -n operater
```

验证 sidecar 注入成功：

```bash
kubectl get pods -n operater
# 每个 Pod 的 READY 列应显示 2/2（应用容器 + Envoy sidecar）
```

### Istio 工作原理

```
Pod 内部结构（注入 sidecar 后）:
┌──────────────────────────────────┐
│  ┌─────────┐  ┌───────────────┐  │
│  │ nginx   │  │ envoy-proxy   │  │
│  │ (应用)   │←→│ (istio sidecar)│ │
│  └─────────┘  └───────────────┘  │
└──────────────────────────────────┘

请求流程:
Pod A 的 envoy → 读取 VirtualService 规则 → 根据 x-version header → 转发到目标 Pod 的 envoy → 目标应用
```

Operator 会自动创建以下资源来配合 Istio：

1. **入口 Service**（`service-a`、`service-b`）：为 default 版本自动创建，提供统一 DNS 名
2. **VirtualService**（`service-a-routing`、`service-b-routing`）：定义 header 路由规则

这些都不需要手动创建，Operator 在 reconcile `BranchEnvironment` CR 时自动管理。

## 第 5 步：创建 master 版本（默认环境）

通过 BranchEnvironment CR 创建 master 版本，包含 service-a 和 service-b。`default: true` 表示这是默认版本，当请求不带 `x-version` header 时流量走这里。

```bash
kubectl apply -f config/samples/master_branchenvironment.yaml
```

Operator 检测到 CR 后会自动创建：
- `Deployment/service-a-master` + `Service/service-a-master`
- `Deployment/service-b-master` + `Service/service-b-master`
- 入口 Service：`Service/service-a`、`Service/service-b`（因为 `default: true`）
- `VirtualService/service-a-routing`、`VirtualService/service-b-routing`

执行后验证：

```bash
kubectl get be -n operater
# 输出示例:
#   NAME     VERSION   DEFAULT   PHASE     SERVICES   AGE
#   master   master    true      Running   2          10s

kubectl get deploy -n operater -l managed-by=multienv-operator
kubectl get svc -n operater -l managed-by=multienv-operator
```

## 第 6 步：创建 dev1 版本

创建 dev1 版本，只包含 service-b（dev1 分支只修改了 service-b）。

```bash
kubectl apply -f config/samples/dev1_branchenvironment.yaml
```

Operator 会自动创建：
- `Deployment/service-b-dev1` + `Service/service-b-dev1`

执行后验证：

```bash
kubectl get be -n operater
# 输出示例:
#   NAME     VERSION   DEFAULT   PHASE     SERVICES   AGE
#   master   master    true      Running   2          60s
#   dev1     dev1      false     Running   1          5s

# 查看所有由 Operator 管理的资源
kubectl get deploy -n operater -l managed-by=multienv-operator
# 应该看到: service-a-master, service-b-master, service-b-dev1

kubectl get svc -n operater -l managed-by=multienv-operator
# 应该看到: service-a-master, service-b-master, service-b-dev1
```

## 第 7 步：验证 Istio header-based 路由

### 7.1 确认 Operator 自动创建的路由资源

```bash
# 查看入口 Service（Operator 为 default 版本自动创建）
kubectl get svc -n operater
# 预期: 除了 service-a-master / service-b-master / service-b-dev1
#       还有 service-a 和 service-b 两个入口 Service

# 查看 VirtualService（Operator 自动创建）
kubectl get virtualservice -n operater
# 预期:
#   service-a-routing   ["service-a"]
#   service-b-routing   ["service-b"]

# 查看路由规则详情
kubectl get vs service-b-routing -n operater -o yaml
```

`service-b-routing` 的路由规则结构：

```yaml
spec:
  hosts:
    - service-b          # 拦截对 service-b 的请求
  http:
    - match:
        - headers:
            x-version:
              exact: master
      route:
        - destination:
            host: service-b-master    # x-version: master → service-b-master
    - match:
        - headers:
            x-version:
              exact: dev1
      route:
        - destination:
            host: service-b-dev1      # x-version: dev1 → service-b-dev1
    - route:
        - destination:
            host: service-b-master    # 无 header → 兜底到 service-b-master
```

### 7.2 给每个版本写入标识页面

当前所有服务都用 nginx 默认页面，内容一样无法区分。先给每个 Pod 写入不同内容：

```bash
kubectl exec -n operater deployment/service-a-master -c service-a -- sh -c 'echo "I am service-a [master]" > /usr/share/nginx/html/index.html'
kubectl exec -n operater deployment/service-b-master -c service-b -- sh -c 'echo "I am service-b [master]" > /usr/share/nginx/html/index.html'
kubectl exec -n operater deployment/service-b-dev1 -c service-b -- sh -c 'echo "I am service-b [dev1]" > /usr/share/nginx/html/index.html'
```

注意 `-c` 指定容器名，因为 Istio 注入后每个 Pod 有 2 个容器（应用 + envoy sidecar）。

### 7.3 验证 header 路由

**通过统一入口 `service-b` 发请求，用 `x-version` header 控制路由去向：**

```bash
# 带 x-version: dev1 → 应该到 service-b-dev1
kubectl exec -n operater deployment/service-a-master -c service-a -- wget -qO- --header="x-version: dev1" http://service-b
# 预期: I am service-b [dev1]

# 带 x-version: master → 应该到 service-b-master
kubectl exec -n operater deployment/service-a-master -c service-a -- wget -qO- --header="x-version: master" http://service-b
# 预期: I am service-b [master]

# 不带 header → default 兜底到 service-b-master
kubectl exec -n operater deployment/service-a-master -c service-a -- wget -qO- http://service-b
# 预期: I am service-b [master]

# service-a 同理
kubectl exec -n operater deployment/service-b-master -c service-b -- wget -qO- http://service-a
# 预期: I am service-a [master]
```

### 7.4 完整请求链路图

```
               ┌─────────────────── Istio VirtualService 路由 ───────────────────┐
               │                                                                  │
客户端 ─→ service-a ─→ Envoy 读取 x-version header                               │
               │                                                                  │
               ├─ x-version: master  →  service-a-master (Pod)                   │
               │                                                                  │
               │                        │ service-a 内部调用 service-b            │
               │                        ↓                                         │
               │              service-b ─→ Envoy 再读 x-version header           │
               │                        ├─ x-version: dev1  → service-b-dev1     │
               │                        ├─ x-version: master → service-b-master  │
               │                        └─ 无 header         → service-b-master  │
               └──────────────────────────────────────────────────────────────────┘
```

关键：`x-version` header 由客户端（或网关）设置一次，Istio sidecar 会在整条调用链上**自动透传**该 header。所以 service-a 调 service-b 时不需要应用代码做任何事，Envoy 会自动带上 header 并路由。

## 第 8 步：清理

```bash
# 删除所有版本（Operator 会自动清理 Deployment、Service、VirtualService）
kubectl delete be --all -n operater

# 卸载 Operator
kubectl delete -f config/manager/manager.yaml
kubectl delete -f config/rbac/role.yaml

# 删除 CRD
kubectl delete -f config/crd/bases/multienv.example.com_branchenvironments.yaml

# （可选）卸载 Istio
istioctl uninstall --purge -y
kubectl delete ns istio-system
```

## CRD 字段说明

```yaml
apiVersion: multienv.example.com/v1alpha1
kind: BranchEnvironment
metadata:
  name: master                  # 版本名称
  namespace: operater           # 命名空间
spec:
  version: "master"             # 版本标识，对应请求头 x-version 的值
  default: true                 # 标记为默认版本（无 header 时 fallback 到这里）
  services:                     # 该版本包含的服务列表
    - name: service-a           #   服务名
      image: nginx:1.25-alpine  #   使用的镜像
      replicas: 1               #   副本数（默认 1）
      port: 80                  #   容器端口
    - name: service-b
      image: nginx:1.25-alpine
      replicas: 1
      port: 80
```

每个版本都是一个独立的 BranchEnvironment CR。master 和 dev1 是平等的，区别只在于：
- `default: true` 的版本是请求无 header 时的 fallback
- 各版本可以包含不同的服务子集（dev1 只改了 service-b，就只声明 service-b）

## Operator 工作原理

1. **Watch**: 持续监听 `BranchEnvironment` CR 的创建、更新、删除事件
2. **Reconcile**: 每次检测到变化，对 `spec.services` 中的每个 service 执行：
   - 创建/更新 `Deployment`：名称为 `{service}-{version}`，设置 OwnerReference 指向 CR
   - 创建/更新 `Service`（版本 Service）：名称为 `{service}-{version}`，ClusterIP 类型
   - 创建/更新 `VirtualService`：基于 `x-version` header 路由到对应 Service
   - 如果版本标记了 `default: true`：
     - 创建/更新**入口 Service**：名称为 `{service}`（无版本后缀），提供统一 DNS 名
     - 在 VirtualService 中追加一条无 header 时的 fallback 路由
3. **Cleanup**: 删除 CR 时，通过 Finalizer 清理 VirtualService 路由，OwnerReference 自动回收 Deployment/Service/入口 Service
4. **Status**: 实时更新 CR 的 Phase（Pending/Running/Failed）、Conditions、各 service 的 Ready 状态

### Operator 创建的资源总览

以 master（default）+ dev1 为例：

| CR | 自动创建的资源 |
|----|--------------|
| master (default: true) | Deployment: service-a-master, service-b-master |
| | Service: service-a-master, service-b-master |
| | **入口 Service: service-a, service-b** |
| | VirtualService: service-a-routing, service-b-routing |
| dev1 | Deployment: service-b-dev1 |
| | Service: service-b-dev1 |
| | VirtualService: 追加 dev1 路由到 service-b-routing |
