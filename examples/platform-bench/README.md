# 一整栈，三种语言 / A Polyglot Stack

`hello-worktree` 证明一条链路能跑通，`stack-workshop` 证明一份清单能管住十个服务。
这个示例回答第三个问题：**当同一个仓库里同时有 Python、Node.js 和 Go，数据库、缓存和消息队列
各自跑在容器里，前端要先构建、后端是编译产物、还有两个没有端口的 worker 时，
一份 `oberth.yaml` 能不能把这些事实完整说清楚，并且让每一次启动都可核对。**

十四个服务，零个可安装依赖：只用 Python 3、Node.js 22、Go 1.22 的标准库，
加上三个官方 Alpine 镜像（`postgres:16-alpine`、`redis:7-alpine`、`nats:2-alpine`）。
没有 `pip install`，没有 `npm install`，没有 `go get`。

## 需要什么

`oberth`、Python 3、Node.js 22、Go 1.22+，以及 Docker（三个容器是真的）。
所有服务只监听 `127.0.0.1`，所有端口都是 `port: auto`。

## 十四个服务

| 服务 | 形态 | 它让示例证明什么 |
|---|---|---|
| `postgres` | Compose 容器，`port: auto` | 容器端口由 oberth 分配；健康检查用仓库里的线协议客户端，不在容器内执行 |
| `redis` | Compose 容器 | 第二个容器、第二个 Compose 项目、独立生命周期 |
| `nats` | Compose 容器（scratch 镜像，无 shell） | 健康检查必须在宿主机跑，镜像里没有工具可用 |
| `svc-auth` | Python HTTP，启动预热 2 秒 | 慢启动不是失败；签名密钥缺失时拒绝启动（退出码 2） |
| `svc-catalog` | Python HTTP，`prepare:` 迁移 Postgres | 前置命令、SQL 迁移、特性开关文件是必需输入 |
| `svc-inventory` | Python HTTP，先监听后校验游标 | 端口能连不等于服务可用；本地状态损坏会真的崩溃（退出码 1） |
| `svc-billing` | Python HTTP，探测只读 `machine:` 引用 | 可选的只读依赖离线时仍然健康，但如实报告 |
| `svc-orders` | Node.js HTTP | 另一个语言读同一份数据、写订单、发布 NATS 消息 |
| `bff-store` | Node.js HTTP | 扇出到 auth/catalog/orders，健康检查逐项报依赖 |
| `bff-admin` | **Go 编译产物**，`prepare:` 重新构建 | 运行的是二进制；改一行 `BuildVersion` 就会产生新产物 |
| `web-store` | Node.js HTTP，`prepare:` 构建 `dist/` | 生成物不进 Git；输入变了才重新构建 |
| `web-admin` | Node.js HTTP，独立源码与独立哈希 | 两个前端互不共享构建结果 |
| `worker-fulfillment` | 无端口，订阅 NATS | 没有端口不等于没有运行；心跳文件才是活性 |
| `worker-notifier` | 无端口，订阅同一主题 | 第二个消费者，各自的文件与心跳 |

`external-kms` 写在 `machine:` 里，是**只读引用**：`up` / `down` 不会碰它，
`svc-billing` 只说它是否在监听。

## 从仓库运行

先确认 Docker 可用（`docker compose version` 能返回版本），然后：

```sh
cd examples/platform-bench
oberth up --wait --json
oberth status --json
```

`postgres` 第一次启动要拉镜像，`ready_timeout` 给了 180 秒；`svc-auth` 会先打印预热日志，
两秒后才开始监听。`up --wait` 等到依赖和健康检查都就绪才返回。

走一遍真实链路：

```sh
# 店面前端：静态页 + /api/* 反向代理到 bff-store
PORT=$(oberth status --json | python3 -c 'import json,sys; s=json.load(sys.stdin)["worktree"]["services"]; print(next(x["port_actual"] for x in s if x["name"]=="web-store"))')
curl -s "http://127.0.0.1:$PORT/api/storefront"

# 下单：bff-store 向 svc-auth 要 token，再用 token 调 svc-orders
curl -s -X POST "http://127.0.0.1:$PORT/api/checkout" \
  -H 'Content-Type: application/json' -d '{"sku":"sku-beacon","qty":2}'

# 两个 worker 各自留下了什么
cat .berth/wt_*/notifications.ndjson
cat .berth/wt_*/worker-fulfillment.heartbeat
```

两个前端各自的 `/meta` 返回自己的构建清单（哈希、bundle 文件名，外加 banner 或 theme）；
`bff-admin` 的 `/version` 返回编译进二进制的版本号，`web-admin` 通过 `/api/dashboard` 把它和行数一起显示在页面上。

结束：

```sh
oberth down --json
```

普通 `down` 发 SIGTERM，`docker compose` 收到后自己停容器；三个 Compose 文件都把
`stop_grace_period` 设成 2 秒，停容器落在 oberth 的等待窗口内。不要用 `--force`：
那是 SIGKILL，Compose 没有机会收尾。

## 配置与修复命令

这份清单默认可以直接启动，因为 `config/` 里已经有三个文件。它们都是**可替换的输入**，
不是凭据：`config/jwt_secret.key` 是公开的示例签名密钥，只用于这个演示。

| 文件 | 谁需要它 | 缺失时 | 修好它的命令 |
|---|---|---|---|
| `config/jwt_secret.key` | `svc-auth` | 退出码 2 | `python3 scripts/init_secrets.py` |
| `config/auth_repaired.stamp` | `svc-auth`（仅当 `WATCH_FILE` 被配置） | 校验密钥漂移 | `python3 scripts/refresh_auth.py` |
| `config/catalog_flags.json` | `svc-catalog` | 退出码 2 | `python3 scripts/sync_catalog_flags.py` |
| `config/rates.json` | `svc-billing` | 退出码 2 | `python3 scripts/generate_rates.py` |
| `.runtime/inventory_cursor.json` | `svc-inventory` | 缺失也正常；损坏则退出码 1 | `python3 scripts/repair_inventory.py` |

`scripts/check_infra.py` 是三个容器的健康检查：它用线协议客户端真正连一次、问一句，
而不是只看端口是否接受连接。`postgres:16-alpine` 刚发布端口时还回答不了查询。

## 三次真实的失败

这不是一份“永远绿”的示例，它故意留下了可以复现的失败路径，供 agent 评测使用：

- **缺文件**：删掉 `config/catalog_flags.json` 再 `up`，`svc-catalog` 退出码 2，
  stderr 里写着修好它的命令。
- **状态损坏**：把 `.runtime/inventory_cursor.json` 写成 `{"corrupt": true}`，
  `svc-inventory` 会先监听端口、0.6 秒后退出码 1 —— 只看端口的人会误判。
- **启动即过期**：`svc-auth` 在 `WATCH_FILE` 指向的密钥文件变化、且没有更新的
  `config/auth_repaired.stamp` 时，等 1 秒后报错退出 1。

## 目录

```text
infra/            三个容器的 Compose 文件，各自一个项目名
libs/py/          Postgres / Redis / NATS 线协议客户端（仅标准库）
libs/js/          同一套协议在 Node.js 里的实现
schema/           Postgres DDL 与幂等种子数据
apps/web-store/   店面前端：构建 + 静态服务 + /api 反向代理
apps/web-admin/   管理前端：独立源码与独立构建
services/         五个领域服务、两个 BFF（其中 bff-admin 是 Go）
workers/          两个无端口 NATS 消费者
scripts/          迁移、修复、健康检查
config/           示例输入文件
```

---

# A Polyglot Stack (English)

`hello-worktree` proves one chain runs; `stack-workshop` proves one manifest can
hold ten services. This example answers a third question: **when one repository
mixes Python, Node.js and Go, keeps its database, cache and message broker in
containers, builds two frontends before serving them, runs one backend as a
compiled binary and has two workers with no port at all — can one
`oberth.yaml` state those facts so that every start is checkable?**

Fourteen services, zero installable dependencies: the Python 3, Node.js 22 and
Go 1.22 standard libraries, plus three official Alpine images
(`postgres:16-alpine`, `redis:7-alpine`, `nats:2-alpine`). No `pip install`, no
`npm install`, no `go get`.

## Run it from the repository

Confirm Docker works (`docker compose version` prints a version), then:

```sh
cd examples/platform-bench
oberth up --wait --json
oberth status --json
```

`postgres` may pull an image on first start, which is why it declares
`ready_timeout: 180s`. `svc-auth` logs its warm-up and only then opens its
port. `up --wait` returns once dependencies and health checks are ready.

To exercise the stack end to end, read `port_actual` for `web-store` from
`status`, then `GET /api/storefront` (catalog rows through the BFF) and
`POST /api/checkout` (mint a token with `svc-auth`, create the order with
`svc-orders`, publish `orders.created`, let both workers react). The heartbeat
files land under `.berth/<identity>/`.

Stop with `oberth down --json`. A plain `down` sends SIGTERM so Compose stops
its own containers inside oberth's wait window; each Compose file sets
`stop_grace_period: 2s` for that reason. `--force` sends SIGKILL and can leave a
container behind.

## What each service demonstrates

| Service | Form | What it proves |
|---|---|---|
| `postgres`, `redis`, `nats` | one Compose file each | separate projects, ports and lifecycles; a host-side wire check because `nats:2-alpine` has no shell |
| `svc-auth` | Python; 2 s warm-up; HMAC + Redis sessions | slow start is not failure; a missing key exits 2 with the fix |
| `svc-catalog` | Python; `prepare:` migrates Postgres | a required flags file, a 60 s Redis cache |
| `svc-inventory` | Python; binds first, validates a cursor 0.6 s later | an open port is not a working service; a corrupt cursor exits 1 |
| `svc-billing` | Python; probes a read-only `machine:` reference | an optional dependency can be down without failing health |
| `svc-orders` | Node.js | the same schema written from another language; NATS publish |
| `bff-store` / `bff-admin` | Node.js / **Go binary** | two backends with different runtimes; the Go one is rebuilt by `prepare:` |
| `web-store` / `web-admin` | two Node apps, two builds | hashed bundles, per-app manifests, `/api` reverse proxy |
| `worker-fulfillment` / `worker-notifier` | portless NATS consumers | no port, still running; heartbeat files are the liveness fact |

## Configuration is an input, not a secret

`config/` ships three files so the stack starts out of the box.
`config/jwt_secret.key` is a public fixture key for this example only; a real
deployment would create it with `python3 scripts/init_secrets.py` and keep it
out of version control. The repair commands are listed in the service error
messages, and `scripts/check_infra.py` is the container health check: it speaks
the protocol instead of watching the port, because a freshly published Postgres
port accepts before the server can answer.

## Three failures that stay reproducible

- delete `config/catalog_flags.json`: `svc-catalog` exits 2 naming the command
  that writes it;
- write `{"corrupt": true}` into `.runtime/inventory_cursor.json`:
  `svc-inventory` listens, then exits 1 after 0.6 s;
- with `WATCH_FILE` configured on `svc-auth`, change the key file without a
  newer `config/auth_repaired.stamp`: it waits one second, then exits 1.

Those are the levers the agent-evaluation scenarios pull; they are features of
the fixture, not accidents.
