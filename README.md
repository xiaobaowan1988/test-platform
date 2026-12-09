# test-platform

轻量级自动化测试平台（Go）：前置造数（MySQL/Redis/ES）→ 正式测试（HTTP/gRPC/WebSocket/Kafka，支持异步重试断言）→ 后置清理（无论成败强制执行）。

## 快速开始

```bash
go build -o runner ./cmd/runner
./runner validate testcases/                       # 只校验 DSL
./runner run -e staging -j 8 --tags smoke \
    --junit report.xml --json report.json --html report.html ./testcases/
./runner server --addr 127.0.0.1:8080 --token $TP_TOKEN   # 控制台：API + 定时 + 历史 + 告警 + Web UI
```

数据源在 `configs/datasources.yaml`（`${VAR}` 从环境变量展开，密码不入库）。

## 执行器（`type:`）

| type | datasource 类型 | 说明 |
| --- | --- | --- |
| `mysql` | mysql | 多语句脚本；SELECT 返回 `rows`，写操作返回 `rows_affected` / `last_insert_id` |
| `redis` | redis | `commands` 为命令行列表，返回 `results` / `result` |
| `es` | es | REST 调用；状态码 ≥ 400 视为错误，`ignore_status: [404]` 可豁免 |
| `http` | http（可选） | 返回 `status_code` / `headers` / `body`；`auth:` 支持 bearer / basic / api_key / hmac_sha256 |
| `grpc` | grpc | 通过 server reflection 调用 unary 方法，无需 proto 文件 |
| `ws` | ws | 发送 `send`，收集 `receive` 条消息，返回 `messages` / `last` |
| `kafka` | kafka | `action: produce` / `consume`（带 `contains` / `key` 过滤与超时） |

自定义签名：Go 里 `executor.RegisterSigner("name", fn)`，YAML 中 `auth: {type: name}`。

## 安全红线

- SQL（AST 解析，解析失败即拒绝）：禁止 DROP / TRUNCATE、无 WHERE 或恒真 WHERE 的 DELETE / UPDATE。
- Redis：禁止 FLUSHALL / FLUSHDB / CONFIG / SHUTDOWN / DEBUG 等与 `KEYS *`。
- ES：禁止删除整个索引、通配符/多索引删除、`_delete_by_query`。
- 环境隔离：数据源 `env` 标签必须等于当前环境；`deny_cidrs` 拒绝字面 IP 落在禁用网段（**不解析域名**）。
- 服务端：非回环地址必须配置 token；运行路径限定在 `--cases` 根目录内（含符号链接校验）。

## 控制台 API

均需 `Authorization: Bearer <token>`（未配置 token 时仅允许回环监听）。

- `POST /api/runs` `{env, paths, tags, jobs, notify:[{type,url}], notify_on}` → 202
- `GET /api/runs`，`GET /api/runs/{id}`（含完整报告）
- `GET|POST /api/schedules`，`PATCH|DELETE /api/schedules/{id}`（5 段 cron）
- 告警类型：`feishu` / `slack` / `wecom` / `generic`，默认仅失败时发送，`notify_on: always` 总是发送。

## CI

`.github/workflows/ci.yml`（单测 + DSL 校验）、`regression.yml`（合并前回归，示例）、`.gitlab-ci.yml`。

## 根据 Merge Request 自动生成用例

```bash
export ANTHROPIC_API_KEY=...            # 仅从环境变量读取
./runner generate -e staging --gitlab-mr https://gitlab.example.com/g/p/-/merge_requests/12   # 需要 GITLAB_TOKEN
./runner generate -e staging --github-pr https://github.com/o/r/pull/34                       # 需要 GITHUB_TOKEN
./runner generate -e staging --git-range origin/main...HEAD --run -j 4   # 本地 diff，生成后立刻执行
./runner generate -e staging --diff-file change.diff --dry-run           # 只打印不落盘
```

GitLab MR 流水线 / GitHub `pull_request` 工作流里会自动识别 diff 范围、MR 编号、标题和描述（见 `.gitlab-ci.yml` 的 `generate-tests`、`.github/workflows/generate-tests.yml`）。
生成结果写到 `testcases/generated/mr-<id>-*.yaml`，带 `generated` 和 `mr-<id>` 标签，文件头标明来源，建议人工评审后再合入。

流程：收集 diff（忽略 lockfile / 二进制 / vendor，超长按预算截断）→ Claude 通过工具调用返回 YAML → **确定性校验** → 不通过则把错误回喂模型修复（最多 3 轮）→ 通过的才落盘。

**安全**：MR 的 diff、标题、描述都是不可信输入，可能诱导模型生成恶意用例，所以不依赖提示词，而是由校验器强制：
- 只能用环境里已配置的 datasource（且类型匹配）；模型看不到地址、DSN、密码。
- http/ws 的 URL 只能是 `{{.base_url}}` 前缀，或环境已配置的主机；不能访问任何其他主机。
- 模板里只能引用用例自己的变量、前面步骤 extract 的变量和 `generate_allowed_vars`（默认只有 `base_url`），读不到密钥；不允许其他模板函数。
- SQL / Redis / ES 复用与运行时相同的危险操作拦截；有 setup 必须有 teardown；步骤数有上限。

注意：diff 与 MR 描述会发送到 Anthropic API。`ANTHROPIC_BASE_URL` 可指向网关，`--model` / `TP_LLM_MODEL` 选择模型。

## 集成测试（真实中间件）

`test/integration` 用 `integration` build tag，对真实 MySQL 8 / Redis 7 / Elasticsearch 8 / Kafka 3.8 验证：
各执行器行为、安全拦截器“被拦截后数据确实还在”、以及完整 YAML 生命周期（含异步轮询与失败路径下 teardown 清理干净）。

```bash
scripts/it-up.sh                                   # docker 起四个服务并等待就绪
go test -race -tags integration -count=1 ./test/integration/
scripts/it-up.sh down
```

Docker Hub 限流时：`TP_IT_REGISTRY=mirror.gcr.io/library/ TP_IT_KAFKA_IMAGE=mirror.gcr.io/apache/kafka:3.8.0 scripts/it-up.sh`。
连接地址可用 `TP_IT_MYSQL_DSN` / `TP_IT_REDIS_ADDR` / `TP_IT_REDIS_PASSWORD` / `TP_IT_ES_ADDR` / `TP_IT_KAFKA_ADDR` 覆盖。
