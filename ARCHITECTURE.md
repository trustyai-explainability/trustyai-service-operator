# Architecture: TrustyAI Service Operator

> Auto-generated on 2026-05-06. Manual edits welcome — re-running the command will overwrite this file.

## Overview

The TrustyAI Service Operator is a Kubernetes operator that manages the lifecycle of AI/ML trust, safety, and evaluation services on OpenShift AI. It deploys and configures three distinct service types — model explainability (TAS), evaluation hub (EvalHub), and NeMo Guardrails — through a single operator binary with dynamic controller registration. LLM evaluation is served by EvalHub's adapter model; the legacy LMES domain (the LMEvalJob CRD and its driver) was retired in 3.7.

Built with kubebuilder v4 and controller-runtime v0.17.0 in Go 1.24, the operator uses a plugin-based architecture where controllers are selectively enabled via a startup flag (`--enable-services`). Each controller watches its own CRD and reconciles the desired state by creating Deployments, Services, Routes, ConfigMaps, RBAC resources, and monitoring infrastructure.

The operator integrates with KServe (optional) for inference service patching, Kueue for queue-backed hardware profiles, Prometheus for monitoring, and OpenShift for route/TLS management. It is deployed via Kustomize with environment-specific overlays (ODH, RHOAI, single-service modes).

## Context Diagram

```mermaid
flowchart TB
    user["Data Scientist / ML Engineer"]
    admin["Cluster Admin"]
    cicd["CI/CD Pipeline"]

    user -->|"creates CRs (kubectl/UI)"| operator
    admin -->|"deploys operator,\nconfigures RBAC"| operator
    cicd -->|"submits EvalHub evaluations"| operator

    subgraph ocp["OpenShift / Kubernetes Cluster"]
        operator["TrustyAI Service Operator"]

        operator -->|"watches/creates"| k8s["Kubernetes API Server"]
        operator -->|"patches InferenceServices"| kserve["KServe (optional)"]
        operator -->|"creates Workloads"| kueue["Kueue (optional)"]
        operator -->|"creates ServiceMonitors"| prom["Prometheus Operator"]
        operator -->|"creates Routes"| route["OpenShift Router"]
        operator -->|"reads config"| dsc["DataScienceCluster (optional)"]
    end

    kserve -.->|"serves models"| models["ML Models"]
    prom -.->|"scrapes metrics"| grafana["Grafana / Monitoring"]
```

## Container Diagram

```mermaid
flowchart TB
    subgraph operator_pod["Operator Pod"]
        manager["manager binary\n(Go, controller-runtime)"]
    end

    subgraph tas_pod["TrustyAI Service Pod(s)"]
        tas_svc["TrustyAI Service\n(explainability, fairness,\ndrift monitoring)"]
        tas_proxy["kube-rbac-proxy\n(auth sidecar)"]
    end

    subgraph evalhub_pod["EvalHub Pod(s)"]
        evalhub_svc["EvalHub Service\n(REST API, job management)"]
        evalhub_metrics["Metrics server\n(port 8081, plain HTTP)"]
    end

    subgraph nemo_pod["NeMo Guardrails Pod(s)"]
        nemo_svc["NeMo Guardrails Server\n(NVIDIA NeMo)"]
    end

    manager -->|"watch CRDs,\ncreate resources"| k8s_api["Kubernetes API"]
    manager -->|"creates/manages"| tas_pod
    manager -->|"creates/manages"| evalhub_pod
    manager -->|"creates/manages"| nemo_pod

    tas_svc -->|"HTTP/gRPC"| model_endpoints["KServe InferenceServices"]
    evalhub_svc -->|"submits evaluation jobs"| k8s_api
    nemo_svc -->|"guards inference"| model_endpoints

    evalhub_svc -->|"SQLite / PostgreSQL"| db["Database"]
    evalhub_svc -->|"OTLP"| otel["OpenTelemetry Collector"]
```

## Component Diagram

### Operator Internals

```mermaid
flowchart LR
    subgraph cmd["cmd/"]
        main["main.go\n(entrypoint, scheme registration,\nflag parsing, leader election)"]
    end

    subgraph controllers["controllers/"]
        registry["controllers.go\n(service registry,\nSetupControllers)"]

        subgraph tas_ctrl["tas/"]
            tas_rec["TrustyAIServiceReconciler"]
            tas_isvc["inference_services.go\n(KServe patching)"]
            tas_deploy["deployment.go"]
            tas_tls["tls.go"]
            tas_route["route.go"]
        end

        subgraph evalhub_ctrl["evalhub/"]
            evalhub_rec["EvalHubReconciler"]
            evalhub_providers["configmap.go\n(provider/collection sync)"]
            evalhub_tenants["tenant_namespaces.go\n(cross-ns tenant provisioning)"]
            evalhub_roles["tenant_roles.go\n(single-mode RBAC)"]
        end

        subgraph nemo_ctrl["nemo_guardrails/"]
            nemo_rec["NemoGuardrailsReconciler"]
            nemo_ca["ca_bundle.go\n(certificate aggregation)"]
        end

        utils["utils/\n(shared helpers)"]
        constants["constants/"]
        metrics["metrics/\n(Prometheus counters)"]
    end

    subgraph api["api/"]
        tas_types["tas/v1, v1alpha1\nTrustyAIService"]
        evalhub_types["evalhub/v1, v1alpha1\nEvalHub"]
        nemo_types["nemo_guardrails/v1alpha1\nNemoGuardrails"]
        common["common/\nCondition, helpers"]
    end

    main --> registry
    registry --> tas_rec
    registry --> evalhub_rec
    registry --> nemo_rec
```

### KServe Integration Modes (TAS Controller)

```mermaid
flowchart TB
    tas["TAS Reconciler"]

    tas -->|"discover"| isvc["InferenceService"]

    isvc -->|"annotation:\nserving.kserve.io/deploymentMode"| check{Deployment Mode?}

    check -->|"ModelMesh"| mm["ModelMesh Mode"]
    check -->|"RawDeployment"| raw["RawDeployment Mode"]
    check -->|"Serverless\n(requires flag)"| sl["Serverless Mode"]

    mm -->|"patch Deployment\nMM_PAYLOAD_PROCESSORS env"| mm_deploy["ModelMesh Deployment"]
    mm -->|"mount TLS certs"| mm_deploy

    raw -->|"patch InferenceService\nset Logger URL (HTTPS)"| raw_isvc["KServe InferenceService"]
    raw -->|"create DestinationRule +\nVirtualService (if Istio)"| istio["Istio Resources"]

    sl -->|"patch InferenceService\nset Logger URL (HTTP)"| sl_isvc["KServe InferenceService"]
```

## Configuration Modes

| Mode | Enabled Services | Use Case | Overlay |
|------|-----------------|----------|---------|
| **ODH (full)** | TAS, NEMO_GUARDRAILS, EVALHUB | Open Data Hub — all AI trust services | `config/overlays/odh/` |
| **RHOAI (full)** | TAS, NEMO_GUARDRAILS, EVALHUB | Red Hat OpenShift AI — production | `config/overlays/rhoai/` |
| **EvalHub only** | EVALHUB | Evaluation hub service only | `config/overlays/evalhub-only/` |
| **NeMo only** | NEMO_GUARDRAILS | NeMo Guardrails only | `config/overlays/mcp-guardrails/` |

### Component Dependency Matrix

| Component | KServe | Kueue | Prometheus | OpenShift Routes | Database |
|-----------|--------|-------|------------|-----------------|----------|
| **TAS** | Optional (3 modes) | -- | Yes (ServiceMonitor) | Yes | Optional (PVC or DB) |
| **EvalHub** | -- | Optional (hardware profiles, workload monitoring) | Yes | Yes | Required (SQLite or PostgreSQL) |
| **NeMo Guardrails** | -- | -- | -- | Yes | -- |

### KServe: Not Mandatory

KServe is **not a mandatory dependency**. The operator behaves as follows:

- **TAS controller**: Watches InferenceService objects. If none exist in the namespace, reconciliation continues without error. When InferenceServices are present, TAS patches them with payload-processing endpoints based on the deployment mode annotation.
- **EvalHub, NeMo**: No KServe dependency.

## Data and Message Flow

### TrustyAI Service Reconciliation

```mermaid
sequenceDiagram
    participant User
    participant K8sAPI as Kubernetes API
    participant TAS as TAS Controller
    participant Deploy as Deployment
    participant ISvc as InferenceService
    participant PVC as PersistentVolumeClaim
    participant SM as ServiceMonitor

    User->>K8sAPI: Create TrustyAIService CR
    K8sAPI->>TAS: Watch event (Add/Update)

    TAS->>K8sAPI: Add finalizer
    TAS->>K8sAPI: Create ServiceAccount
    TAS->>K8sAPI: Reconcile TLS Service + certs

    alt Storage = PVC
        TAS->>K8sAPI: Create PVC
    else Storage = DATABASE
        TAS->>K8sAPI: Validate DB credentials Secret
    end

    TAS->>K8sAPI: Create/Update Deployment
    TAS->>K8sAPI: Create internal Service
    TAS->>K8sAPI: Create ServiceMonitor
    TAS->>K8sAPI: Create Route

    opt InferenceServices exist
        TAS->>K8sAPI: List InferenceServices
        loop Each InferenceService
            TAS->>ISvc: Patch with TAS endpoint URL
        end
    end

    TAS->>K8sAPI: Update status (Ready)
    TAS-->>TAS: Requeue after 30s
```

### EvalHub Provider/Collection Flow

```mermaid
sequenceDiagram
    participant Admin as Cluster Admin
    participant K8sAPI as Kubernetes API
    participant EH as EvalHub Controller
    participant OpNS as Operator Namespace
    participant InstanceNS as Instance Namespace
    participant TenantNS as Tenant Namespace
    participant EHPod as EvalHub Pod

    Admin->>K8sAPI: Create EvalHub CR
    K8sAPI->>EH: Watch event

    EH->>K8sAPI: Validate database config
    EH->>K8sAPI: Create ServiceAccount

    alt spec.tenancy = multi and instance NS has tenant label
        EH->>K8sAPI: Set InvalidPlacement status, halt
    else spec.tenancy = multi (default)
        EH->>K8sAPI: List tenant-labelled namespaces
        loop Each tenant namespace
            EH->>TenantNS: Create job SA, RoleBindings, service-CA CM
            EH->>TenantNS: Upsert evalhub-discovery ConfigMap
        end
    else spec.tenancy = single
        EH->>InstanceNS: Create evalhub-tenant-admin and evalhub-user Roles
        EH->>InstanceNS: Create evalhub-tenant-admin-binding
    end

    EH->>OpNS: List system Provider ConfigMaps (by label)
    EH->>OpNS: List system Collection ConfigMaps (by label)
    EH->>InstanceNS: Copy matched system ConfigMaps

    EH->>InstanceNS: Discover tenant Provider ConfigMaps (type=tenant)
    EH->>InstanceNS: Discover tenant Collection ConfigMaps (type=tenant)

    EH->>K8sAPI: Create Deployment (system + tenant volume mounts)
    EH->>K8sAPI: Create API Service (port 8443, HTTPS via kube-rbac-proxy)
    EH->>K8sAPI: Create metrics Service (port 8081, plain HTTP, cluster-internal)
    EH->>K8sAPI: Create Route

    opt ServiceMonitor CRD available
        EH->>K8sAPI: Create ServiceMonitor (targets metrics Service, HTTP, no TLS)
    end

    EHPod->>EHPod: Load system providers from /config/providers/
    EHPod->>EHPod: Load system collections from /config/collections/
    EHPod->>EHPod: Load tenant providers from /config/providers/tenant/
    EHPod->>EHPod: Load tenant collections from /config/collections/tenant/

    EH->>K8sAPI: Update status (Ready, URL, active providers)
```

## Dependencies

### Mandatory

- **Kubernetes** v1.19+ or **OpenShift** v4.6+
- **controller-runtime** v0.17.0 — operator framework
- **client-go** v0.29.2 — Kubernetes API client
- **Prometheus Operator** — for ServiceMonitor CRD (operator creates these)

### Optional

- **KServe** v0.12.1 — enables TAS inference service patching
- **Kueue** v0.6.2 — enables queue-backed hardware profiles for EvalHub submissions
- **Istio** — enables DestinationRule/VirtualService creation for service mesh traffic management (TAS with RawDeployment mode)
- **OpenShift Routes** — enables external HTTP/HTTPS access via Routes (gracefully skipped on vanilla Kubernetes)
- **DataScienceCluster** — enables DSC-based configuration merging (ODH/RHOAI environments)

## Key Design Decisions

- **Dynamic controller registration via `init()`**: Each service registers its setup function at import time. The `--enable-services` flag selects which controllers to start. This allows a single binary to serve multiple deployment profiles without conditional compilation.
- **Component-based Kustomize**: Services are modelled as Kustomize Components, enabling mix-and-match RBAC and CRD inclusion per overlay without duplication.
- **Cache disabled for high-churn resources**: ConfigMaps, Secrets, Pods, and Services bypass the informer cache to prevent OOM in large clusters. The ~50ms direct-read latency is acceptable for these infrequent lookups.
- **ConfigMap-driven operator configuration**: All image references and runtime parameters live in a ConfigMap (`trustyai-service-operator-config`), not hardcoded. Overlays swap the ConfigMap contents per environment.
- **Finalizer-based cleanup**: Every controller uses finalizers to ensure child resources (PVCs, ConfigMaps, Routes, RBAC bindings) are properly cleaned up on CR deletion.
- **EvalHub tenancy modes**: EvalHub supports `spec.tenancy: multi` (default) and `single`. In **multi** mode, a control-plane EvalHub serves tenant namespaces labelled `evalhub.trustyai.opendatahub.io/tenant`, provisioning job ServiceAccounts, ClusterRole RoleBindings, service-CA ConfigMaps, and discovery ConfigMaps in each tenant namespace. Multi-tenant instances cannot be placed in a tenant-labelled namespace (InvalidPlacement). In **single** mode, EvalHub deploys directly in the workload namespace with no cross-namespace propagation; the operator creates convenience Roles (`evalhub-tenant-admin`, `evalhub-user`) for namespace users. System provider/collection ConfigMaps are copied from the operator namespace; tenant-provided ConfigMaps (labelled `type=tenant`) are discovered in the instance namespace and mounted at `/config/providers/tenant/` and `/config/collections/tenant/` (separate from `/config/providers/` and `/config/collections/`) to avoid shadowing system configs. Switching modes cleans up stale cross-namespace resources (single) or convenience Roles (multi). Tenant ConfigMap changes hot-reload via a ConfigMap watch without editing the CR.

## Deployment

The operator is deployed via Kustomize with environment-specific overlays. A single Deployment runs the operator binary with selected services enabled.

```mermaid
flowchart TB
    subgraph cluster["OpenShift / Kubernetes Cluster"]
        subgraph op_ns["Operator Namespace (trustyai-service-operator-system)"]
            op_deploy["Operator Deployment\n(1 replica, leader-elected)"]
            op_cm["ConfigMap\n(image refs, params)"]
            op_sa["ServiceAccount\n(controller-manager)"]
            provider_cms["Provider/Collection\nConfigMaps"]
        end

        subgraph user_ns["User Namespace(s)"]
            tas_cr["TrustyAIService CR"] --> tas_deploy["TAS Deployment\n+ kube-rbac-proxy"]
            evalhub_cr["EvalHub CR"] --> evalhub_deploy["EvalHub Deployment"]
            nemo_cr["NemoGuardrails CR"] --> nemo_deploy["NeMo Deployment"]
        end

        subgraph infra["Cluster Infrastructure"]
            prom["Prometheus\n(scrapes ServiceMonitors)"]
            router["OpenShift Router\n(exposes Routes)"]
            kserve_ctrl["KServe Controller\n(optional)"]
            kueue_ctrl["Kueue Controller\n(optional)"]
        end
    end

    op_deploy -->|"watches CRDs in"| user_ns
    op_deploy -->|"reads config from"| op_cm
    op_deploy -->|"copies providers to"| user_ns
    tas_deploy -.->|"patched by TAS"| kserve_ctrl
    evalhub_deploy -.->|"queued by"| kueue_ctrl
```

### Build and Deploy

```bash
# Build
make docker-build IMG=quay.io/trustyai/trustyai-service-operator:latest

# Deploy with ODH overlay (all services)
make deploy OVERLAY=odh

# Deploy with single-service overlay
make deploy OVERLAY=evalhub-only

# Local development
make run ENABLED_SERVICES=TAS,EVALHUB
```

## Directory Structure

```
trustyai-service-operator/
├── cmd/
│   └── main.go                    # Entrypoint, scheme registration, flag parsing
├── api/
│   ├── common/                    # Shared types (Condition)
│   ├── tas/v1/                    # TrustyAIService v1 (storage version)
│   ├── tas/v1alpha1/              # TrustyAIService v1alpha1 (deprecated)
│   ├── evalhub/v1/                # EvalHub v1 (storage version)
│   ├── evalhub/v1alpha1/          # EvalHub v1alpha1
│   └── nemo_guardrails/v1alpha1/  # NemoGuardrails types
├── controllers/
│   ├── controllers.go             # Service registry (init-based registration)
│   ├── tas/                       # TAS reconciler (KServe, TLS, storage)
│   ├── evalhub/                   # EvalHub reconciler (providers, tenancy, DB)
│   ├── nemo_guardrails/           # NeMo reconciler (CA bundles)
│   ├── utils/                     # Shared reconciliation helpers
│   ├── constants/                 # Shared constants
│   └── metrics/                   # Prometheus metric definitions
├── config/
│   ├── base/                      # Base Kustomize layer (manager, params)
│   ├── components/                # Per-service CRDs, RBAC (Kustomize Components)
│   ├── overlays/                  # Environment overlays (odh, rhoai, evalhub-only, ...)
│   ├── configmaps/evalhub/        # Provider and collection YAML definitions
│   ├── rbac-base/                 # Shared RBAC (leader election, auth proxy)
│   ├── prometheus/                # ServiceMonitor definitions
│   └── samples/                   # Example CRs
├── tests/                         # Integration tests (envtest)
├── hack/                          # Build scripts, RBAC extraction, provider sync
├── Dockerfile                     # Multi-stage build (UBI9 Go → UBI8 minimal)
├── Makefile                       # Build, test, deploy targets
└── go.mod                         # Go 1.24, controller-runtime v0.17.0
```
