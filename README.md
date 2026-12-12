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
| `browser` | web | 无头 Chrome 驱动前端页面，见下文「前端 E2E」 |

自定义签名：Go 里 `executor.RegisterSigner("name", fn)`，YAML 中 `auth: {type: name}`。

## 前端 E2E（`type: browser`）

通过 chromedp 驱动无头 Chrome，把 UI 操作和后端断言放在同一个用例里：

```yaml
steps:
  - name: 页面下单
    type: browser
    datasource: shop_web              # type: web，addr 为被测站点
    params:
      actions:
        - goto: /shop
        - fill: {selector: "[data-testid=sku]", value: "{{.sku}}"}
        - click: "[data-testid=submit]"
        - wait_text: {selector: "[data-testid=msg]", contains: "已下单"}
        - text: {selector: "[data-testid=order-no]", as: order_no}
    assert:
      - texts.order_no != ""
      - len(console_errors) == 0       # 页面不能有未捕获异常 / console.error
  - name: 库里确认                      # 复用 mysql/redis/kafka/es 步骤验证后端副作用
    type: mysql
    ...
```

动作：`goto`、`fill`、`click`、`press`、`wait_visible`、`wait_hidden`、`wait_text`、`text`、`count`。结果：`url`、`title`、`texts`、`counts`、`console_errors`。

* **一个步骤 = 一个隔离的浏览器会话**（独立 cookie / 存储），所以把完整流程（含登录）放进同一个步骤；步骤之间不共享登录态。
* **只能访问数据源 `addr` 的域名和 `allow_hosts`**：`goto`、页面内的图片 / fetch / 重定向都会被拦截（含失败时报告被拦截的地址）。不能注入任意 JS。
* 失败时自动保存截图和页面 HTML 到 `$TP_ARTIFACT_DIR`（默认 `./test-artifacts`），路径写在错误信息里；CI 里把该目录作为 artifact 上传即可。
* 选择器请用 `data-testid` / `id` / `name`，不要依赖样式 class 或文案。
* 环境变量：`TP_CHROME_BIN` 指定浏览器，root 或 `TP_CHROME_NO_SANDBOX=1` 时自动 `--no-sandbox`。需要机器上装有 Chrome / Chromium。
* `runner generate` 同样支持前端 MR：模型从 diff 中的 `data-testid` 生成 browser 用例，经同一套校验（只能 `goto` 站内路径、动作白名单）。**如果某个成功路径会产生数据而现有数据源无法清理，模型不会写它，而是在 `NOT COVERED` 里列出原因**，由你决定是手测还是增加可清理的数据源。

## 如何验证平台本身（以及它做不到什么）

"能完成所有测试"无法被证明，能证明的是三件具体的事：

| 问题 | 怎么验证 | 命令 |
| --- | --- | --- |
| 判定可信吗：有没有假通过 / 假失败？ | 25 个"正确结论已知"的用例跑在内置目标服务上：断言、重试、teardown 保证、变量隔离、超时、安全拦截 | `runner selftest` |
| 这个自检本身会不会永远是绿的？ | 向平台源码逐个注入 12 个 bug（断言失效、teardown 跳过、重试吞错、守卫失效等），自检必须报错 | `scripts/selftest-mutation.sh` |
| 能测什么、不能测什么？ | 能力矩阵：每行"需求 → 步骤类型 → 状态 → 证据测试"，测试会校验证据真实存在、且每个执行器都在矩阵里 | `runner selftest --capabilities` |

矩阵里明确列出了**不支持**的部分（压测、安全扫描、视觉回归、原生 App、验证码 / SSO 等），见 `internal/selftest/capabilities.yaml`。
生成用例的有效性另用变异测试评估（`test/eval`）。要在你们自己的系统上证明有效，需要用你们的历史缺陷做回归：看自动化用例能否在修复前失败。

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

## 根据 Merge Request 自动生成用例（通过 Claude Code CLI）

本程序**不调用任何 HTTP API**：生成用例时在子进程里运行本机的 `claude -p`（Claude Code CLI，使用你自己的登录/授权）。

```bash
# 在特性分支上：自动对比 origin/main（或 origin/master、main、master），生成后立即执行
./runner generate -e staging --run -j 4

./runner generate -e staging --git-range origin/main...HEAD --dry-run   # 只打印，不落盘
./runner generate -e staging --diff-file change.diff                      # 任意 unified diff
# 可选：直接读 MR（走 GitLab/GitHub REST，需 GITLAB_TOKEN / GITHUB_TOKEN）
./runner generate -e staging --gitlab-mr https://gitlab.example.com/g/p/-/merge_requests/12
./runner generate -e staging --github-pr https://github.com/o/r/pull/34
```

GitLab MR 流水线 / GitHub `pull_request` 工作流里会自动识别 diff 范围、MR 编号、标题和描述（见 `.gitlab-ci.yml` 的 `generate-tests`、`.github/workflows/generate-tests.yml`）。
生成结果写到 `testcases/generated/mr-<id>-*.yaml`，带 `generated` 和 `mr-<id>` 标签，文件头标明来源，建议人工评审后再合入。
可用 `--claude-bin` / `TP_CLAUDE_BIN` 指定可执行文件，`--model` 选择模型，`--claude-timeout` 限时。

流程：收集 diff（忽略 lockfile / 二进制 / vendor，超长按预算截断）→ `claude -p` 按 JSON Schema 返回 YAML → **确定性校验** → 不通过则把“上一版用例 + 错误”拼进新提示让模型修复（最多 3 轮，无状态）→ 通过的才落盘。

**安全**：MR 的 diff、标题、描述都是不可信输入，可能诱导模型生成恶意用例。因此两层防护：

1. `claude` 子进程被加固：所有内置工具被禁用（`--tools ""`，它只能回答，不能读文件或执行命令），在空的临时目录中运行，不加载 MCP/技能/项目设置，不落会话；环境变量只透传白名单（`PATH`/`HOME`/代理/`ANTHROPIC_*`/`CLAUDE_*`/`AWS_*` 等），数据源密码不会传给它。如认证需要其他变量，用 `--pass-env NAME`。
2. 不依赖提示词，由校验器强制：
   - 只能用环境里已配置且类型匹配的 datasource；模型看不到地址、DSN、密码。
   - http/ws 的 URL 只能是 `{{.base_url}}` 前缀或环境已配置的主机，不能访问其他主机。
   - 模板里只能引用用例自己的变量、前面步骤 extract 的变量和 `generate_allowed_vars`（默认只有 `base_url`），读不到密钥；不允许其他模板函数；`assert`/`extract` 是表达式，不允许出现 `{{ }}`。
   - SQL / Redis / ES 复用与运行时相同的危险操作拦截；有 setup 必须有 teardown；步骤数有上限。

注意：diff 与 MR 描述会由 CLI 发送给 Claude。CI 中需要先安装并授权 `claude`（工作流里给出了示例，令牌用 `claude setup-token` 生成）。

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
