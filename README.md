# MultiEnv Operator

一个用于实践 Kubernetes Operator 开发的学习项目。

通过自定义 CRD `BranchEnvironment` 实现泳道式多版本发布：所有版本（master、dev1、dev2...）都通过 CR 声明式创建，按请求头 `x-version` 路由流量到对应版本。

## 场景

```
master (default): ServiceA + ServiceB
dev1:             ServiceB（只修改了 B）

请求 (无 header)        -> service-a-master, service-b-master
请求 (x-version: dev1)  -> service-a-master, service-b-dev1
```

## 项目结构

```
├── api/v1alpha1/                          # CRD 类型定义
│   ├── branchenvironment_types.go         #   Spec / Status 结构体
│   ├── groupversion_info.go               #   GVK 注册
│   └── zz_generated.deepcopy.go           #   DeepCopy 实现
├── internal/controller/
│   ├── branchenvironment_controller.go    #   Reconcile 核心逻辑
│   ├── resources.go                       #   Deployment / Service 构建
│   └── virtualservice.go                  #   Istio VirtualService 路由规则
├── cmd/main.go                            # 程序入口
├── config/
│   ├── crd/bases/                         # CRD YAML 定义
│   ├── rbac/                              # RBAC 权限
│   ├── manager/                           # Operator Deployment
│   └── samples/                           # 示例 YAML
└── Dockerfile                             # 构建 Operator 镜像
```

## 文档

- 完整的部署操作手册见 [GUIDE.md](GUIDE.md)
- Istio 路由方案详解与对比见 [ISTIO.md](ISTIO.md)
