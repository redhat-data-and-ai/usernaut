# Usernaut Developer Documentation

Welcome to Usernaut! This guide provides a comprehensive overview of the project architecture, core components, and development workflows. By the end of this document, you should have a solid understanding of how Usernaut works and be ready to contribute.

---

## Table of Contents

- [Usernaut Developer Documentation](#usernaut-developer-documentation)
  - [Table of Contents](#table-of-contents)
  - [Overview](#overview)
    - [Key Features](#key-features)
    - [How It Works (High Level)](#how-it-works-high-level)
  - [Architecture](#architecture)
    - [Architecture Highlights](#architecture-highlights)
  - [Flow Diagram](#flow-diagram)
    - [Data Flow Summary](#data-flow-summary)
  - [Core Components](#core-components)
    - [1. Custom Resource Definition (Group CRD)](#1-custom-resource-definition-group-crd)
    - [2. Group Controller (GroupReconciler)](#2-group-controller-groupreconciler)
    - [3. Backend Clients](#3-backend-clients)
    - [4. Store Layer](#4-store-layer)
    - [5. Cache Layer](#5-cache-layer)
    - [6. Periodic Tasks Controller](#6-periodic-tasks-controller)
    - [7. HTTP API Server](#7-http-api-server)
  - [Data Flow](#data-flow)
    - [User Onboarding Flow](#user-onboarding-flow)
    - [User Offboarding Flow (Automatic)](#user-offboarding-flow-automatic)
  - [Configuration](#configuration)
    - [Configuration Structure](#configuration-structure)
    - [Spec validation rules](#spec-validation-rules)
    - [Secret Loading](#secret-loading)
    - [Environment Selection](#environment-selection)
  - [Project Structure](#project-structure)
  - [Getting Started](#getting-started)
    - [Startup Sequence](#startup-sequence)
      - [Key Startup Details\*\*](#key-startup-details)
    - [Ramp Up](#ramp-up)
    - [Prerequisites](#prerequisites)
    - [Development Environment Setup](#development-environment-setup)
  - [Development Guidelines](#development-guidelines)
  - [Testing](#testing)
  - [Debugging](#debugging)
  - [Troubleshooting](#troubleshooting)

---

## Overview

**Usernaut** is a Kubernetes Operator that manages user accounts and teams across multiple SaaS platforms. It leverages Kubernetes as the orchestration engine, providing a unified, declarative interface for:

- **Creating** user accounts across Fivetran, GitLab, Snowflake, and Red Hat Rover
- **Managing** team memberships consistently across all platforms
- **Synchronizing** user data from LDAP to backend systems
- **Automating** user offboarding when employees leave the organization

### Key Features

| Feature                    | Description                                          |
| -------------------------- | ---------------------------------------------------- |
| **Declarative Management** | Define user groups as Kubernetes Custom Resources    |
| **Multi-Backend Support**  | Fivetran, GitLab, Snowflake, Red Hat Rover           |
| **LDAP Integration**       | Fetches user details from corporate LDAP directory   |
| **Nested Groups**          | Groups can include other groups with cycle detection |
| **Query-based Groups**     | Members can be defined by LDAP queries (filters with and/or) |
| **Automatic Offboarding**  | Removes inactive users from backends every 24 hours  |
| **REST API**               | Query user group memberships via HTTP                |

### How It Works (High Level)

1. **Admin creates a `Group` CR** specifying members (users, groups, and/or LDAP query) and target backends
2. **GroupReconciler watches** for Group CR changes
3. **Controller fetches user data** from LDAP
4. **Controller syncs** users and team memberships to each backend
5. **Background job** periodically checks for inactive users and offboards them

---

## Architecture

```
┌─────────────────────────────────────────────────────────────────────────────┐
│                              Kubernetes Cluster                             │
├─────────────────────────────────────────────────────────────────────────────┤
│                                                                             │
│  ┌─────────────────┐         ┌───────────────────────────────────────────┐  │
│  │   Group CRD     │────────▶│              GroupReconciler              │  │
│  │   (v1alpha1)    │         │                                           │  │
│  │                 │         │  1. Fetch unique members (recursive)      │  │
│  │  - group_name   │         │  2. Acquire cache lock                    │  │
│  │  - members      │         │  3. Fetch LDAP data for each user         │  │
│  │    (users,      │         │  4. Process each backend:                 │  │
│  │     groups,     │         │     - Create/get team                     │  │
│  │     ldap_query) │         │     - Create users if needed              │  │
│  │  - backends[]   │         │     - Add/remove team members             │  │
│  └─────────────────┘         │  5. Update cache indexes                  │  │
│                              │  6. Update CR status                      │  │
│                              └───────────────────┬───────────────────────┘  │
│                                                  │                          │
│  ┌─────────────────┐                             │                          │
│  │ Periodic Tasks  │                             ▼                          │
│  │   Controller    │         ┌───────────────────────────────────────────┐  │
│  │                 │         │            Backend Clients                │  │
│  │ UserOffboarding │         │                                           │  │
│  │   Job (24h)     │────────▶│  ┌──────────┐ ┌──────────┐ ┌───────────┐  │  │
│  │                 │         │  │ Fivetran │ │  GitLab  │ │ Snowflake │  │  │
│  │  - Check LDAP   │         │  └────┬─────┘ └────┬─────┘ └─────┬─────┘  │  │
│  │  - Remove users │         │       │            │             │        │  │
│  │  - Clean cache  │         │  ┌────┴────────────┴─────────────┴────┐   │  │
│  └─────────────────┘         │  │          Red Hat Rover             │   │  │
│                              │  └────────────────────────────────────┘   │  │
│                              └───────────────────┬───────────────────────┘  │
│                                                  │                          │
│  ┌─────────────────┐         ┌───────────────────┴───────────────────────┐  │
│  │   HTTP API      │         │              Store Layer                  │  │
│  │   Server        │────────▶│                                           │  │
│  │   (Gin)         │         │  ┌───────────┐ ┌───────────┐ ┌─────────┐  │  │
│  │                 │         │  │UserStore  │ │GroupStore │ │MetaStore│  │  │
│  │ GET /backends   │         │  └─────┬─────┘ └─────┬─────┘ └────┬────┘  │  │
│  │ GET /user/groups│         │        │             │            │       │  │
│  └─────────────────┘         │  ┌─────┴─────────────┴────────────┴────┐  │  │
│                              │  │         Cache (Redis/Memory)        │  │  │
│                              │  └─────────────────────────────────────┘  │  │
│                              └───────────────────────────────────────────┘  │
│                                                                             │
│  ┌───────────────────────────────────────────────────────────────────────┐  │
│  │                        External Dependencies                          │  │
│  │                                                                       │  │
│  │                        ┌──────────────┐                               │  │
│  │                        │  LDAP Server │                               │  │
│  │                        └──────────────┘                               │  │
│  └───────────────────────────────────────────────────────────────────────┘  │
│                                                                             │
└─────────────────────────────────────────────────────────────────────────────┘
```

### Architecture Highlights

- **Controller Pattern**: Follows the Kubernetes controller pattern - watch, reconcile, update status
- **Namespace-Scoped**: Watches only the `usernaut` namespace by default (configurable via the `WATCHED_NAMESPACE` env var, which accepts a comma separated list of namespaces, e.g. `usernaut,dataverse`)
- **Shared Cache Mutex**: A `sync.RWMutex` shared between controllers prevents race conditions during cache read/write operations
- **All-or-Nothing Cache Updates**: Cache indexes (user:groups, group members, user_list) are only updated if ALL backends succeed. If any backend fails, no cache indexes are updated to maintain consistency. Individual user/team cache entries are updated per-backend during processing.
- **Finalizers**: Ensure proper cleanup when Group CRs are deleted
- **Preload on Startup**: Fetches all users/teams from all backends concurrently to populate cache before reconciliation begins
- **Leader Election**: Supports multi-replica deployments with leader election (LeaderElectionID: `dd1e5158.operator.dataverse.redhat.com`)
- **Circuit Breaker**: All backend clients use Hystrix circuit breaker pattern with connection pooling and retry logic
- **Health Probes**: Exposes `/healthz` and `/readyz` endpoints on port 8081 for Kubernetes health checks

## Flow Diagram

```mermaid
flowchart TB
    subgraph K8S["☸️ Kubernetes Cluster"]
        direction TB

        subgraph CRD["Custom Resources"]
            GroupCR["📋 Group CR<br/><i>- group_name</i><br/><i>- members (users, groups, ldap_query)</i><br/><i>- backends</i>"]
        end

        subgraph Controllers["Usernaut Controllers"]
            GC["🔄 Group Controller<br/><i>Reconciles Group CRs</i>"]
            PTC["⏰ Periodic Tasks<br/><i>Offboarding Jobs</i>"]
        end

        subgraph API["REST API Server"]
            HTTP["🌐 HTTP API<br/><i>/api/v1/user/:email/groups</i><br/><i>/api/v1/backends</i>"]
        end

        subgraph Store["Data Store"]
            CACHE["🗄️ Cache Layer<br/><i>User, Group, Team stores</i>"]
        end
    end

    subgraph External["External Systems"]
        LDAP["🔐 LDAP Server<br/><i>Corporate Directory</i><br/><i>User Authentication</i>"]
        REDIS["📦 Redis<br/><i>Distributed Cache</i>"]
    end

    subgraph Backends["SaaS Backends"]
        FT["📊 Fivetran<br/><i>Data Pipelines</i>"]
        GL["🦊 GitLab<br/><i>Git Repositories</i>"]
        SF["❄️ Snowflake<br/><i>Data Warehouse</i>"]
        RV["🎯 Red Hat Rover<br/><i>User Directory</i>"]
    end

    %% Main reconciliation flow
    GroupCR -->|"Watch & Reconcile"| GC
    GC -->|"1. Fetch User Data"| LDAP
    LDAP -->|"User Details"| GC
    GC -->|"2. Cache Operations"| CACHE
    CACHE <-->|"Persist"| REDIS

    %% Backend sync
    GC -->|"3. Create Users"| FT
    GC -->|"3. Create Users"| GL
    GC -->|"3. Create Users"| SF
    GC -->|"3. Create Users"| RV

    GC -->|"4. Sync Teams"| FT
    GC -->|"4. Sync Teams"| GL
    GC -->|"4. Sync Teams"| SF
    GC -->|"4. Sync Teams"| RV

    %% Periodic offboarding
    PTC -->|"Check Active Users"| LDAP
    PTC -->|"Get User List"| CACHE
    PTC -->|"Remove Inactive"| FT
    PTC -->|"Remove Inactive"| GL
    PTC -->|"Remove Inactive"| SF
    PTC -->|"Remove Inactive"| RV

    %% API flow
    HTTP -->|"Query Groups"| CACHE

    %% LDAP sync for GitLab
    GL -.->|"LDAP Sync"| LDAP

    %% Styling
    classDef k8s fill:#326CE5,stroke:#fff,color:#fff
    classDef external fill:#FF6B6B,stroke:#fff,color:#fff
    classDef backend fill:#4ECDC4,stroke:#fff,color:#fff
    classDef controller fill:#95E1D3,stroke:#333,color:#333
    classDef store fill:#F38181,stroke:#fff,color:#fff

    class GroupCR k8s
    class GC,PTC controller
    class LDAP,REDIS external
    class FT,GL,SF,RV backend
    class CACHE,HTTP store
```

### Data Flow Summary

| Flow                 | Description                                                                                                |
| -------------------- | ---------------------------------------------------------------------------------------------------------- |
| **Reconciliation**   | Group CR changes trigger the controller to fetch LDAP data, update cache, and sync users/teams to backends |
| **User Onboarding**  | Controller creates users in configured backends and adds them to the appropriate teams                     |
| **Team Management**  | Teams are created/updated in backends based on Group CR spec; members are synced automatically             |
| **Auto-Offboarding** | Periodic job checks LDAP for inactive users and removes them from all backends                             |
| **API Queries**      | REST API serves user group membership info from the cache layer                                            |

---

## Core Components

### 1. Custom Resource Definition (Group CRD)

**Location**: `api/v1alpha1/group_types.go`

The `Group` CRD is the primary API for Usernaut. It defines:

```yaml
apiVersion: operator.dataverse.redhat.com/v1alpha1
kind: Group
metadata:
  name: dataverse-platform-team
  namespace: usernaut
spec:
  group_name: "dataverse-platform-team" # group name should match CR name
  members:
    users: # Direct user members (LDAP usernames)
      - "jsmith"
      - "mjohnson"
    groups: # Nested groups (references other Group CRs)
      - "dataverse-platform-admin"
    # Optional: LDAP query to resolve members dynamically
    ldap_query:
      options:  # deprecated search fallbacks (backward-compatible)
        include_indirect_reports: true
        include_manager: false
      result_options:  # post-search member-set transforms
        include_only_managers: true
        include_only_managers_of_result: false
        include_managers_of_result: false
      operator: and   # "and" or "or"
      filters:
        - key: manager       # See below for all possible keys
          criteria: equals   # equals | contains | not
          value: "jsmith"    # for key=manager, use user ID only (expanded to uid=value,baseUserDN)
          options:           # only valid when key is manager
            include_indirect_reports: true
            include_manager: false
        - key: title
          criteria: contains
          value: "engineer"
  backends: # Target platforms
    - name: fivetran
      type: fivetran
    - name: gitlab
      type: gitlab
status:
  reconciledUsers: # List of reconciled users
    - "jsmith"
    - "mjohnson"
  conditions: # Standard Kubernetes conditions
    - type: GroupReadyCondition
      status: "True"
      message: "Group reconciled successfully"
  backends: # Per-backend status
    - name: fivetran
      type: fivetran
      status: true
      message: "Successful"
    - name: gitlab
      type: gitlab
      status: true
      message: "Successful"
```

**Key Types**:

| Type          | Description                                                                 |
| ------------- | --------------------------------------------------------------------------- |
| `GroupSpec`   | Desired state: group name, members, target backends                         |
| `GroupStatus` | Observed state: reconciled users, conditions, backend statuses             |
| `Members`     | `users` (direct), `groups` (nested), `ldap_query` (optional) |
| `LDAPQuery`   | `operator` (`and` or `or`), `filters`, optional `options` / `result_options`. `options.include_indirect_reports` / `include_manager` fall back onto root-level manager filters that omit filter `options` (backward-compatible; not nested). `result_options.include_only_managers`, `include_only_managers_of_result`, and `include_managers_of_result` transform the final member set after search. |
| `LDAPFilter`  | `key` (LDAP attribute name), `criteria` (`equals`, `contains`, `not`), `value`, optional `options` (only when `key` is `manager` and `criteria` is `equals`). See **Valid filter keys** below. For `key=manager`, use user ID only (username); it is expanded to full DN. |
| `LDAPFilterOptions` | Per manager filter: `include_indirect_reports`, `include_manager` (bool, optional). |
| `Backend`     | Backend identifier with `name` and `type`                                   |

**Valid filter keys** (LDAP attribute names supported in `ldap_query.filters[].key`):

| Key                  | Description        |
| -------------------- | ------------------ |
| `givenName`          | First Name         |
| `displayName`        | Preferred Name    |
| `rhatJobTitle`       | Business Card Title |
| `title`              | Job Title          |
| `employeeType`       | Employee Type     |
| `manager`            | Manager (use **user ID** as value; expanded to full DN) |
| `rhatCostCenter`     | Cost Center Number |
| `rhatCostCenterDesc` | Cost Center Name  |
| `rhatGeo`            | Red Hat Geo        |
| `co`                 | Country            |
| `st`                 | State              |
| `rhatLocation`       | Location           |
| `rhatOfficeLocation` | Office             |
| `rhatOfficeFloor`    | Office Floor       |
| `roomNumber`         | Desk Number        |

Members from `ldap_query` are resolved at reconcile time via LDAP search and merged with `users` and nested `groups` (after cycle-aware expansion). For **`key=manager`**, always use just the **user ID** (username) as `value`; the controller expands it to `uid=<value>,<baseUserDN>` when building the LDAP filter. Filter `options` are allowed only on `key=manager` with `criteria=equals` (nested filters enforced at reconcile). Root `options.include_indirect_reports` / `include_manager` fall back onto root-level manager filters that omit filter `options` (backward-compatible; not nested). Filters that set `options` explicitly are not overridden. After search, `result_options.include_only_managers` filters the set to people who have reports, `include_only_managers_of_result` replaces the set with each member's LDAP manager, and `include_managers_of_result` appends those managers. For other keys, use the literal attribute value.

---

### 2. Group Controller (GroupReconciler)

**Location**: `internal/controller/group_controller.go`

The heart of Usernaut. This controller watches Group CRs and ensures the actual state matches the desired state.

#### Parallel Reconciliation

The Group controller supports parallel reconciliation of multiple Group resources using controller-runtime's `controller.maxConcurrentReconciles` option. This allows multiple Group CRs to be processed simultaneously.

**Configuration:**

Parallel reconciliation is configured via the `controller.maxConcurrentReconciles` setting in your configuration file:

```yaml
controller:
  maxConcurrentReconciles: 5  # Process up to 5 Group CRs concurrently
```

- Default: 1 
- Recommended Production: 5-10 

**Reconciliation Flow**:

```
┌─────────────────────────────────────────────────────────────────────────┐
│                         Reconcile() Function                            │
├─────────────────────────────────────────────────────────────────────────┤
│                                                                         │
│  1. Fetch Group CR                                                      │
│     └── If not found → return (deleted)                                 │
│     └── If deletion timestamp → handleDeletion()                        │
│                                                                         │
│  2. Add finalizer if missing                                            │
│                                                                         │
│  3. Set owner references (for nested groups)                            │
│                                                                         │
│  4. Set status to "Waiting"                                             │
│                                                                         │
│  5. Fetch unique members (recursive, cycle-aware)                       │
│     └── fetchUniqueGroupMembers() handles nested groups + ldap_query    │
│     └── LDAP query members resolved via GetQueryMembers()               │
│     └── deduplicateMembers() removes duplicates                         │
│                                                                         │
│  6. Acquire cache mutex (shared lock)                                   │
│                                                                         │
│  7. Fetch LDAP data for all members                                     │
│     └── fetchLDAPData() populates allLdapUserData map                   │
│                                                                         │
│  8. Process all backends                                                │
│     └── For each backend in spec.backends:                              │
│         ├── Create backend client                                       │
│         ├── Setup LDAP sync (if GitLab)                                 │
│         ├── Fetch or create team                                        │
│         ├── Create users in backend (if not exists)                     │
│         ├── Determine users to add/remove                               │
│         └── Update team membership                                      │
│                                                                         │
│  9. Update cache indexes (only if all backends succeed)                 │
│     └── user:groups reverse index                                       │
│     └── group members                                                   │
│     └── user list                                                       │
│                                                                         │
│  10. Update CR status                                                   │
│      └── Set conditions and backend statuses                            │
│                                                                         │
└─────────────────────────────────────────────────────────────────────────┘
```

**Key Methods**:

| Method                           | Purpose                                        |
| -------------------------------- | ---------------------------------------------- |
| `Reconcile()`                    | Main reconciliation loop                       |
| `fetchUniqueGroupMembers()`      | Recursively fetches members from nested groups |
| `fetchLDAPData()`                | Gets user details from LDAP                    |
| `processSingleBackend()`         | Handles one backend (create team, sync users)  |
| `fetchOrCreateTeam()`            | Gets team from cache or creates in backend     |
| `createUsersInBackendAndCache()` | Creates users that don't exist                 |
| `processUsers()`                 | Determines who to add/remove from team         |
| `handleDeletion()`               | Cleanup when Group CR is deleted               |

**Member resolution**:

- **Nested groups**: Groups can reference other groups via `spec.members.groups`. The controller uses a `visitedGroups` map to detect cycles, recursively fetches all members, deduplicates the final list, and sets owner references for garbage collection.
- **LDAP query**: When `spec.members.ldap_query` is set, the controller builds an LDAP filter from the spec (see `pkg/clients/ldap/query.go`), runs a search, and merges the resulting UIDs with members from `users` and expanded `groups`.

---

### 3. Backend Clients

**Location**: `pkg/clients/`

Backend clients implement a common interface to interact with different SaaS platforms.

**Client Interface** (`pkg/clients/client.go`):

```go
type Client interface {
    // User operations
    FetchAllUsers(ctx) (map[string]*structs.User, map[string]*structs.User, error)
    FetchUserDetails(ctx, userID) (*User, error)
    CreateUser(ctx, *User) (*User, error)
    DeleteUser(ctx, userID) error

    // Team operations
    FetchAllTeams(ctx) (map[string]structs.Team, error)
    FetchTeamDetails(ctx, teamID) (*Team, error)
    CreateTeam(ctx, *Team) (*Team, error)
    DeleteTeamByID(ctx, teamID) error

    // Team membership
    FetchTeamMembersByTeamID(ctx, teamID) (map[userID]*User, error)
    AddUserToTeam(ctx, teamID, userIDs []string) error
    RemoveUserFromTeam(ctx, teamID, userIDs []string) error
}
```

**Supported Backends**:

| Backend       | Location                    | Description                                                          |
| ------------- | --------------------------- | -------------------------------------------------------------------- |
| **Fivetran**  | `pkg/clients/fivetran/`     | Data pipeline platform; uses official go-fivetran SDK                |
| **GitLab**    | `pkg/clients/gitlab/`       | Git hosting; supports LDAP sync via Rover dependency                 |
| **Snowflake** | `pkg/clients/snowflake/`    | Data warehouse; manages users and roles                              |
| **Rover**     | `pkg/clients/redhat_rover/` | Red Hat internal user directory; used for LDAP sync in GitLab groups |

**Special Dependencies**:

- **GitLab** requires **Rover** backend to be enabled for LDAP group synchronization
- All clients use `pkg/request/httpclient` with Hystrix circuit breaker and retry logic

**Client Factory**:

```go
// clients.New() creates the appropriate client based on type
client, err := clients.New(backendName, backendType, appConfig.BackendMap)
```

---

### 4. Store Layer

**Location**: `pkg/store/`

The store layer provides a typed abstraction over the cache with automatic key prefixing and JSON serialization.

**Store Types**:

| Store             | Key Format               | Purpose                                                             |
| ----------------- | ------------------------ | ------------------------------------------------------------------- |
| `UserStore`       | `user:<email>`           | Maps user email → backend IDs                                       |
| `TeamStore`       | `team:<transformedName>` | Preload cache with transformed team names from backends             |
| `GroupStore`      | `group:<groupName>`      | Group data including members and backends                           |
| `MetaStore`       | `user_list`              | List of all user UIDs across all backends                           |
| `UserGroupsStore` | `user:groups:<email>`    | Reverse index: user email → groups they belong to (for API queries) |

**Example Usage**:

```go
// Store is initialized in main.go
dataStore := store.New(cache)

// Set a user's backend ID
err := dataStore.User.SetBackend(ctx, "user@example.com", "fivetran_fivetran", "usr_abc123")

// Get all groups a user belongs to
groups, err := dataStore.UserGroups.GetGroups(ctx, "user@example.com")

// Get group members
members, err := dataStore.Group.GetMembers(ctx, "data-engineering-team")
```

**Data Structures**:

```go
// GroupData stored in GroupStore
type GroupData struct {
    Members  []string               // User emails
    Backends map[string]BackendInfo // backendKey → BackendInfo
}

type BackendInfo struct {
    ID   string // Backend-specific team ID
    Name string // Backend name (e.g., "fivetran")
    Type string // Backend type (e.g., "fivetran")
}
```

---

### 5. Cache Layer

**Location**: `pkg/cache/`

Provides a unified interface for caching with two implementations.

**Cache Interface**:

```go
type Cache interface {
    Get(ctx, key string) (interface{}, error)
    GetByPattern(ctx, keyPattern string) (map[string]interface{}, error)
    Set(ctx, key, value string, ttl time.Duration) error
    Delete(ctx, key string) error
}
```

**Implementations**:

| Driver   | Location              | Use Case                                       |
| -------- | --------------------- | ---------------------------------------------- |
| `memory` | `pkg/cache/inmemory/` | Local development; uses go-cache               |
| `redis`  | `pkg/cache/redis/`    | Production; persistent, shared across replicas |

**Configuration**:

```yaml
cache:
  driver: "redis" # or "memory"
  redis:
    host: localhost
    port: "6379"
    database: 0
```

---

### 6. Periodic Tasks Controller

**Location**: `internal/controller/periodic_tasks_controller.go`

Runs background jobs that aren't triggered by CR changes.

**User Offboarding Job** (`internal/controller/periodicjobs/job_usernaut_offboarding.go`):

Runs every 24 hours to clean up inactive users:

```
┌─────────────────────────────────────────────────────────────────┐
│                   User Offboarding Job Flow                     │
├─────────────────────────────────────────────────────────────────┤
│                                                                 │
│  1. Get user list from cache                                    │
│                                                                 │
│  2. For each user:                                              │
│     ├── Check if user exists in LDAP                            │
│     ├── If NOT in LDAP:                                         │
│     │   ├── Delete from backends (except GitLab, Rover)         │
│     │   ├── Remove from user cache                              │
│     │   └── Remove from user_list                               │
│     └── If in LDAP: skip (user is active)                       │
│                                                                 │
│  3. Log results                                                 │
│                                                                 │
└─────────────────────────────────────────────────────────────────┘
```

**Note**: GitLab and Rover are skipped during offboarding to preserve access.

---

### 7. HTTP API Server

**Location**: `internal/httpapi/`

A Gin-based REST API for querying Usernaut data.

**Endpoints**:

| Method | Path                         | Description                    |
| ------ | ---------------------------- | ------------------------------ |
| `GET`  | `/api/v1/status`             | Health check (unauthenticated) |
| `GET`  | `/api/v1/backends`           | List enabled backends          |
| `GET`  | `/api/v1/user/:email/groups` | Get groups a user belongs to   |

**Authentication**: Basic auth with users defined in config:

```yaml
apiServer:
  address: "0.0.0.0:8080"
  auth:
    enabled: true
    basic_users:
      - username: "app1"
        password: env|APP1_PASSWORD # Loaded from environment
```

**Example Response** (`GET /api/v1/user/jsmith@example.com/groups`):

```json
{
  "email": "jsmith@example.com",
  "groups": [
    {
      "name": "data-engineering",
      "backends": [
        { "name": "fivetran", "type": "fivetran" },
        { "name": "gitlab", "type": "gitlab" }
      ]
    }
  ]
}
```

---

## Data Flow

### User Onboarding Flow

```
Admin creates Group CR
         │
         ▼
┌─────────────────────────────┐
│    GroupReconciler          │
│    watches Group CRs        │
└─────────────┬───────────────┘
              │
              ▼
┌─────────────────────────────┐
│  Fetch members recursively  │
│  (nested groups + ldap_query)│
└─────────────┬───────────────┘
              │
              ▼
┌─────────────────────────────┐
│  Fetch LDAP data for each   │
│  user (email, name, etc.)   │
└─────────────┬───────────────┘
              │
              ▼
┌─────────────────────────────┐    ┌──────────────────┐
│  For each backend:          │───▶│  Backend API     │
│  - Create team if needed    │    │  (Fivetran, etc) │
│  - Create users if needed   │◀───│                  │
│  - Sync team membership     │    └──────────────────┘
└─────────────┬───────────────┘
              │
              ▼
┌─────────────────────────────┐    ┌──────────────────┐
│  Update cache indexes       │───▶│  Redis/Memory    │
│  - user → backends          │    │                  │
│  - user → groups            │    └──────────────────┘
│  - group → members          │
└─────────────┬───────────────┘
              │
              ▼
┌─────────────────────────────┐
│  Update Group CR status     │
│  with success/failure       │
└─────────────────────────────┘
```

### User Offboarding Flow (Automatic)

```
Every 24 hours
       │
       ▼
┌──────────────────────────┐
│  Get all users from      │
│  user_list cache         │
└───────────┬──────────────┘
            │
            ▼
┌──────────────────────────┐    ┌──────────────────┐
│  For each user:          │───▶│  LDAP Server     │
│  Check if in LDAP        │◀───│                  │
└───────────┬──────────────┘    └──────────────────┘
            │
            ▼
     User in LDAP?
        │
   ┌────┴────┐
   │ Yes     │ No
   ▼         ▼
 Skip    ┌─────────────────────┐
         │  Delete from:       │
         │  - Fivetran          │
         │  - Snowflake         │
         │  (Skip GitLab/Rover) │
         └──────────┬──────────┘
                    │
                    ▼
         ┌─────────────────────┐
         │  Remove from cache  │
         │  - user entry       │
         │  - user_list        │
         └─────────────────────┘
```

---

## Configuration

**Location**: `appconfig/`

Configuration is loaded via Viper with environment-specific overlays.

### Configuration Structure

```yaml
# Application settings
app:
  name: "usernaut"
  version: "0.0.1"
  environment: "default"
  debug: true

# LDAP connection
ldap:
  server: "ldap://ldap.example.com:389"
  baseDN: "ou=users,dc=example,dc=com"
  userDN: "uid=%s,ou=users,dc=example,dc=com"
  userSearchFilter: "(objectClass=person)"
  attributes: ["mail", "uid", "cn", "sn", "displayName"]

# Cache configuration
cache:
  driver: "redis" # "redis" or "memory"
  redis:
    host: localhost
    port: "6379"
    database: 0
    password: ""

# Backend definitions
backends:
  - name: fivetran
    type: "fivetran"
    enabled: true
    connection:
      apiKey: file|/path/to/fivetran_key
      apiSecret: file|/path/to/fivetran_secret

  - name: gitlab
    type: "gitlab"
    enabled: true
    depends_on: # GitLab can depend on Rover for LDAP sync
      name: "rover"
      type: "rover"
    connection:
      url: "https://gitlab.example.com"
      token: env|GITLAB_TOKEN
      parent_group_id: 12345

# Group name transformation patterns
pattern:
  default:
    - input: "dataverse-platform-([a-z0-9]+)"
      output: "$1_group"

# HTTP API settings
apiServer:
  address: "0.0.0.0:8080"
  auth:
    enabled: true
    basic_users:
      - username: "app1"
        password: env|APP1_PASSWORD
  cors:
    allowed_origins: ["http://localhost:3000"]
```

### Spec validation rules

`controllerConfig.specValidationRules` is keyed by namespace. A namespace with no entry is not checked. When an entry exists, reconcile rejects the Group CR unless `spec.group_name` and `spec.backends` match that entry.

```yaml
controllerConfig:
  maxConcurrentReconciles: 15
  specValidationRules:
    <namespace>:
      group:
        allowServiceAccounts: true
        groupName:
          prefix: "<prefix>" # spec.group_name must start with this
        backends:
          allowedBackendTypes: ["rover"] # each spec.backends[].type must be in this list
```

| Field | Effect |
| ----- | ------ |
| `group.groupName.prefix` | When set, `spec.group_name` must start with this value. An empty prefix allows any name. |
| `group.backends.allowedBackendTypes` | When non-empty, every `spec.backends[].type` must be in this list. An empty list allows any backend type. |
| `group.allowServiceAccounts` | When `true` and the rules above pass, Rover membership sync includes members of type `serviceaccount` as well as `user`. Defaults to `false`. When `false`, service accounts listed in `spec.members.users` are ignored and the rest of the group still reconciles. |

Configure a service-account LDAP filter separately from the normal user filter:

```yaml
ldap:
  userSearchFilter: "(|(objectClass=person)(objectClass=inetOrgPerson))"
  serviceAccountObjectFilter: "(&(objectClass=serviceAccount)(accountStatus=active))" # adapt to your directory
  attributes: ["mail", "uid", "cn", "sn", "displayName"]
```

`serviceAccountObjectFilter` is optional when every namespace disables or omits `group.allowServiceAccounts`. If any namespace opts in, configure a non-empty service-account filter; otherwise configuration loading fails. A supplied filter must have valid LDAP syntax. Both filters accept surrounding parentheses or no surrounding parentheses.

Bulk membership lookups query `userSearchFilter` and `serviceAccountObjectFilter` separately, then merge the results by UID. LDAP evaluates the full filters, including compound conditions. Identities matching both filters are classified as service accounts. This requires two searches per batch when a service-account filter is configured, and one otherwise. The controller includes service accounts only for Rover in opted-in namespaces; other backends retain person-only membership. UID and email existence lookups combine the two filters with OR so the offboarding job recognizes matching service accounts.

`uid` is requested automatically. Identities excluded by the search or missing from LDAP are omitted from `reconciledUsers`. Existing Rover users and service accounts are always fetched so undesired memberships can be removed, including after opt-out. Rover additions and deletions both use type `user`. After changing `allowServiceAccounts`, restart the operator to load the configuration, then force reconcile the Group to apply it immediately (including removing Rover service accounts after opt-out). Otherwise, the existing reconciliation schedule applies.

```sh
kubectl label group <group-name> -n <namespace> operator.dataverse.redhat.com/force-reconcile=true --overwrite
```

### Secret Loading

Secrets can be loaded from:

- **Files**: `file|/path/to/secret`
- **Environment variables**: `env|SECRET_NAME`

### Environment Selection

Set `APP_ENV` to load specific config overlay:

```bash
APP_ENV=local make run    # Loads appconfig/local.yaml
APP_ENV=prod make run     # Loads appconfig/prod.yaml
```

---

## Project Structure

```
usernaut/
├── api/v1alpha1/                    # CRD type definitions
│   ├── group_types.go               # Group CRD spec and status
│   └── groupversion_info.go         # API version registration
│
├── cmd/main.go                      # Application entry point
│
├── internal/
│   ├── controller/
│   │   ├── group_controller.go      # Main reconciler
│   │   ├── periodic_tasks_controller.go
│   │   └── periodicjobs/            # Background jobs
│   │       └── job_usernaut_offboarding.go
│   │
│   └── httpapi/                     # REST API
│       ├── handlers/                # Route handlers
│       ├── middleware/              # Auth, CORS
│       └── server/                  # Server setup
│
├── pkg/
│   ├── cache/                       # Cache interface + implementations
│   │   ├── inmemory/                # In-memory (go-cache)
│   │   └── redis/                   # Redis implementation
│   │
│   ├── clients/                     # Backend clients
│   │   ├── client.go                # Common interface
│   │   ├── fivetran/
│   │   ├── gitlab/
│   │   ├── ldap/
│   │   ├── redhat_rover/
│   │   └── snowflake/
│   │
│   ├── common/structs/              # Shared data structures
│   ├── config/                      # Configuration loading
│   ├── logger/                      # Logging setup
│   ├── request/httpclient/          # HTTP client with resiliency
│   ├── store/                       # Cache abstraction layer
│   └── utils/                       # Utility functions
│
├── config/                          # Kubernetes manifests
│   ├── crd/                         # CRD YAML
│   ├── rbac/                        # RBAC rules
│   ├── manager/                     # Deployment manifests
│   └── samples/                     # Example CRs
│
├── appconfig/                       # Application config files
│   ├── default.yaml
│   └── local.yaml                   # Local dev (gitignored)
│
└── test/e2e/                        # End-to-end tests
```

---

## Getting Started

### Startup Sequence

When Usernaut starts, it follows this initialization sequence:

1. Load Configuration (appconfig/\*.yaml)
   ├─▶ Environment-specific overlay (APP_ENV variable)
   └─▶ Resolve secrets from files/environment variables

2. Initialize LDAP Connection
   └─▶ Connect to corporate LDAP server

3. Initialize Cache
   ├─▶ Redis (production) or In-Memory (development)
   └─▶ Create shared sync.RWMutex for concurrency control

4. Initialize Store Layer
   └─▶ Wrap cache with typed stores (User, Team, Group, Meta, UserGroups)

5. Preload Cache (Parallel)
   ├─▶ For each enabled backend:
   │ ├─▶ Fetch all users → store in UserStore
   │ └─▶ Fetch all teams → store in TeamStore
   └─▶ Wait for all backends to complete

6. Setup Controllers
   ├─▶ GroupReconciler (watches Group CRs)
   └─▶ PeriodicTasksReconciler (UserOffboarding job)

7. Start HTTP API Server (async)
   └─▶ Listen on :8080 with Basic Auth

8. Start Manager
   ├─▶ Leader election (if enabled)
   ├─▶ Health probes on :8081
   └─▶ Begin reconciliation loop

#### Key Startup Details\*\*

- Cache preload uses goroutines for parallel backend fetching (see `main.go:270-372`)
- Shared mutex is created once and passed to all components
- HTTP API starts asynchronously in a separate goroutine
- Manager start is blocking and runs until SIGTERM/SIGINT

---

### Ramp Up

Before diving into development, familiarize yourself with:

- [Kubernetes Basics](https://kubernetes.io/docs/tutorials/kubernetes-basics/)
- [Custom Resource Definitions](https://kubernetes.io/docs/tasks/extend-kubernetes/custom-resources/custom-resource-definitions/)
- [Operator SDK](https://sdk.operatorframework.io/docs/)
- [Operator SDK Go Documentation](https://sdk.operatorframework.io/docs/building-operators/golang/)

### Prerequisites

- Go version v1.24.2+
- Operator SDK version v1.39.2+
- Git
- Docker/Podman
- Kubernetes cluster (Minikube, Kind, or cloud provider)
  - [Minikube](https://minikube.sigs.k8s.io/docs/start)
  - [Kind](https://kind.sigs.k8s.io/docs/user/quick-start/#installation)

### Development Environment Setup

1. **Clone the Repository**:

   ```bash
   git clone https://github.com/redhat-data-and-ai/usernaut.git && cd usernaut
   ```

2. **Install Dependencies**:

   ```bash
   go mod tidy
   ```

3. **Start a Kubernetes Cluster**:

   ```bash
   # Check if you have a running cluster
   kubectl cluster-info

   # If no cluster is running, create a Kind cluster
   kind create cluster

   # Verify the cluster is running
   kubectl cluster-info
   ```

4. **Generate Mock Files**:

   ```bash
   make mockgen
   ```

5. **Install the CRDs**:

   ```bash
   make install
   ```

6. **Build the Operator**:

   ```bash
   make build
   ```

7. **Setup the AppConfig**:

   Create `appconfig/local.yaml` with your configurations (LDAP, backend credentials, etc.). This file is gitignored.

8. **Run the Operator Locally**:

   ```bash
   APP_ENV=local make run
   ```

9. **Test with a Sample CR**:

   ```bash
   kubectl apply -f config/samples/v1alpha1_group.yaml
   # Or use a query-based group (members from LDAP query):
   kubectl apply -f config/samples/v1alpha1_group_querybased.yaml
   ```

---

## Development Guidelines

- **Code Style**: Follow Go conventions. Use `gofmt` and `golangci-lint`
- **Testing**: Write unit tests for new features. Run `make test`
- **Documentation**: Document code with clear comments
- **Commits**: Use format `type(scope): subject` (e.g., `feat(controller): add retry logic`)
- **Pull Requests**: Keep changes small and focused

---

## Testing

Run unit tests:

```bash
make test
```

Tests use:

- `envtest` for Kubernetes API testing
- Mock clients for backend testing
- Miniredis for cache testing

---

## Debugging

- **Logs**: The operator uses logrus for structured logging
- **Kubernetes Debugging**:

  ```bash
  kubectl describe group <group-name>
  kubectl logs -f deployment/usernaut-controller-manager
  ```

- **Debugger**: Use `dlv` for step-through debugging

---

## Troubleshooting

| Issue                   | Solution                                       |
| ----------------------- | ---------------------------------------------- |
| CRD not found           | Run `make install`                             |
| Operator not responding | Check logs with `kubectl logs`                 |
| Cache connection errors | Verify Redis is running                        |
| LDAP errors             | Check LDAP server connectivity and credentials |
| Backend API errors      | Verify API credentials in config               |

For more issues, consult the [Operator SDK documentation](https://sdk.operatorframework.io/docs/).
