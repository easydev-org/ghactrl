# ghactrl

从外部**实时驱动**一个正在运行的 GitHub Actions 作业（job），并把作业内部运行的服务发布出来。

本文件是**端到端使用流程**：把它当作 runner 工厂，配合
[gha-runner](https://github.com/easydev-org/gha-runner) 的可复用工作流使用 —— fork 仓库、创建 GitHub
App、把 secret 放到组织（org）、写一个 `ci.py`、然后 dispatch。

> English: **[README.md](README.md)**。

---

## 目录

1. [整体模型](#1-整体模型)
2. [前置条件](#2-前置条件)
3. [Fork / 使用仓库](#3-fork--使用仓库)
4. [创建 GitHub App（用于跨仓 dispatch）](#4-创建-github-app用于跨仓-dispatch)
5. [把 App 的变量和 secret 放到组织](#5-把-app-的变量和-secret-放到组织)
6. [运行 relay（两种模式）](#6-运行-relay两种模式)
7. [业务仓库：一个 ci.py + 一个 workflow](#7-业务仓库一个-cipy--一个-workflow)
8. [触发并查看](#8-触发并查看)
9. [单独使用 CLI（实时控制台）](#9-单独使用-cli实时控制台)
10. [排错](#10-排错)

---

## 1. 整体模型

```
业务仓库（你的）                         gha-runner（组织工厂）                 子 runner
──────────────                          ──────────────────────                 ─────────
ci.py（定义所有 Task）                    orchestrate.yml                        console-child.yml
ci.yml ── uses: .../orchestrate.yml ───▶  • 下载 ghactrl-orchd（release）          • checkout + ghactrl action
            path/entry/targets             • 启动 relay + cloudflared 隧道        • agent 拨号到 relay
                                           • 把 console-child.yml dispatch  ───▶  • 运行 Python 定义的 Job
                                             进 gha-runner（用 App token）           （orchestrator 驱动）
                                           • 每个子 runner 一出现就立刻驱动
```

- **业务仓库**只写 Python（`ci.py`），加一个只含单 job 的 workflow 去调用可复用的 `orchestrate.yml`。
  它**不写** `actions/checkout`、**不写** App-token 步骤、**不写** runner 标签。
- **gha-runner** 是组织级的「runner 工厂」：编排（relay、隧道、dispatch、驱动子 runner）全由它负责。
- **ghactrl** 提供三个二进制：`ghactrl-orchd`（编排守护进程，`orchestrate.yml` 会下载它）、
  `ghactrl-agent`（运行在每个子 runner 里）、`ghactrl-cli`（你机器上，用于单独实时控制台）。

运行的每个东西都是一个 **Task**，由若干 **Job** 组成；**操作系统写在 Python 里**（`Task(os="...")`），
不写在 YAML 里。

---

## 2. 前置条件

| 需要的 | 用途 |
|---|---|
| 一个**组织**（或用户）拥有这些仓库 | App 安装 + 共享 secret 放这里 |
| **gha-runner** 仓库可访问 | 可复用工作流的本体 |
| **ghactrl** 的 release 可访问 | `orchestrate.yml` 下载 `ghactrl-orchd-<os>-<arch>`；子 runner 下载 `ghactrl-agent-<os>-<arch>` |
| 安装到组织的 **GitHub App** | `GITHUB_TOKEN` **不能** dispatch 到**另一个**仓库；App 每次运行铸造一个只作用于 `gha-runner` 的短期 token |
| 一个 **relay**（可选） | `''` = 每次运行一个临时 quick tunnel（最简单）；或你自建的共享 `wss://` 服务 |

> quick tunnel（`relay: ''`，默认）**不需要** relay 主机、**不需要** operator key —— 第一次跑就用它。
> 共享 relay 用于在本地用一条 CLI 观察/驱动**多个**运行，见 [§6](#6-运行-relay两种模式)。

---

## 3. Fork / 使用仓库

你**不必** fork：`orchestrate.yml@main` 和 `action@main` 直接引用公开的 `easydev-org` 仓库。
若要用**你自己的**版本，把下面这些 fork 到你的组织：

1. **`gha-runner`** —— 可复用工作流（`orchestrate.yml`、`console-child.yml`）+ Python SDK
   （`sdk/gharunner`）。fork 后注意：工作流里写死了
   `FACTORY_REPO: easydev-org/gha-runner`、`repositories: gha-runner`、`owner: easydev-org`，
   **改成你的 fork**。
2. **`ghactrl`** —— 二进制。可直接用 `easydev-org/ghactrl` release 里的
   `ghactrl-orchd-*` / `ghactrl-agent-*`；或 fork 后自己发版（推一个 `v*` tag，`release` 工作流用
   Makefile 构建全部资产）。

**业务仓库**随后只需两个文件（见 [§7](#7-业务仓库一个-cipy--一个-workflow)）。

---

## 4. 创建 GitHub App（用于跨仓 dispatch）

orchestrator 运行在**你业务仓库**的 workflow 里，但它必须 **dispatch `gha-runner` 里的一个 workflow**
（另一个仓库）。调用方的 `GITHUB_TOKEN` 做不到，所以用一个 GitHub App，每次运行铸造短期 token，且只
作用于 `gha-runner`。

1. **创建 App** —— 组织 → *Settings → Developer settings → GitHub Apps → New GitHub App*。
   - 名字：如 `my-runner-factory`。
   - Homepage：随意。
   - **Webhook**：取消勾选 *Active*（不需要）。
   - **Repository permissions（仓库权限）**：
     - **Actions: Read and write**  ← 必需（dispatch + 取消子 run、读状态）
     - **Contents: Read-only**      ← 子 runner 要 checkout 仓库
     - **Packages: Read and write** ← 仅当你的 Job 需要 push/pull ghcr 上的 OCI 产物
   - **Where can this App be installed**：*Only on this account*（你的组织）。
   - 创建。
2. **安装 App** —— App 页面：*Install App → Install* 选你的组织；选 **Only select repositories →
   `gha-runner`**（App 只需要 `gha-runner`）。
3. **记下 App ID** —— App 页面顶部（`App ID: 123456`）。它就是变量 `RUNNERS_APP_ID`。
4. **生成私钥** —— *App 页面 → Private keys → Generate a private key*，下载一个 `.pem`。它的**全部内容**
   就是 secret `RUNNERS_APP_PRIVATE_KEY`。

> 用细粒度 PAT（对 `gha-runner` 有 *Actions: write*）也能work，但 App token 会自动轮换，是推荐方式；
> `orchestrate.yml` 用的是 `actions/create-github-app-token`。

---

## 5. 把 App 的变量和 secret 放到组织

放到**组织级**（这样所有业务仓库都能继承）—— 组织 → *Settings → Secrets and variables → Actions*：

| 类型 | 名称 | 值 |
|---|---|---|
| **Variable（变量）** | `RUNNERS_APP_ID` | [§4](#4-创建-github-app用于跨仓-dispatch) 的 App ID（如 `123456`） |
| **Secret** | `RUNNERS_APP_PRIVATE_KEY` | **整个** `.pem` 文件内容（含 BEGIN/END 行） |
| **Secret**（可选） | `GHACTRL_OPERATOR_KEY` | 仅当用**共享** relay（[§6](#6-运行-relay两种模式））；relay 的 operator key |

业务仓库以 `secrets: inherit` 调用工作流，因此会拿到这些组织级 secret/变量。
（若想按仓库作用域，就在该仓库的 *Settings → Secrets and variables* 里加同样名字。）

可复用工作流精确读取：`vars.RUNNERS_APP_ID`、`secrets.RUNNERS_APP_PRIVATE_KEY`、以及（可选）
`secrets.GHACTRL_OPERATOR_KEY`。

---

## 6. 运行 relay（两种模式）

可复用工作流有个 `relay` 输入，用来选两种布置之一：

### A. Quick tunnel —— `relay: ''`（默认，零基础设施）

`orchd` 在运行期间起一个**进程内 relay** 和一个 `cloudflared` **quick tunnel**。子 runner 拨号到公开的
`wss://…trycloudflare.com`。无需 relay 主机、无需 operator key、除 App 外在无需任何 secret。**先跑就用它。**

### B. 共享 relay —— `relay: wss://relay.example.com/ws`

跑一个长期 relay，这样**本地 `ghactrl-cli`** 能观察/驱动**任何**使用该 relay 的运行
（`ghactrl-cli task watch`、`task logs`、`task ls`）。步骤：

```sh
# 在一台可从公网访问、且 TLS 会转发 WebSocket + HTTP 的主机上：
export GHACTRL_OPERATOR_KEY=<一段长随机密钥>          # operator key
export GHACTRL_ADDR=wss://relay.example.com/ws         # runner 拨号的公开 wss://
ghactrl-server -http :8080
```

然后把 `relay: wss://relay.example.com/ws` 传给工作流，并把同一密钥存成组织 secret
`GHACTRL_OPERATOR_KEY`（[§5](#5-把-app-的变量和-secret-放到组织)）。完整的 systemd + Cloudflare 隧道
部署见 [`deploy/deploy.sh`](deploy/deploy.sh)，拓扑见 [docs/tunnel-modes.md](docs/tunnel-modes.md)。

> relay 是**内存态**：relay 重启会丢掉在途的控制台。secret/job/jobname 都不会在重启后存活。

---

## 7. 业务仓库：一个 ci.py + 一个 workflow

业务仓库只有两个文件：

```
your-repo/
├── ci.py                          # 编排本体：定义所有 Task；按 dispatch 选子集
└── .github/workflows/ci.yml       # 一次可复用工作流调用
```

**`.github/workflows/ci.yml`** —— 整个 workflow：

```yaml
name: ci
on:
  workflow_dispatch:
    inputs:
      targets: { description: "all | name | a,b", required: false, default: all }

jobs:
  ci:
    # orchestrator 会 dispatch 子 run（可能还要推 ghcr），所以要 GRANT 这些权限
    #（被调用工作流不能超过调用方的权限）：
    permissions:
      actions: write
      contents: read
      packages: write
    uses: easydev-org/gha-runner/.github/workflows/orchestrate.yml@main   # 或你的 fork
    with:
      path: .          # 存放 ci.py（及其 import 的模块/数据）的目录
      entry: ci.py     # `path` 里的入口脚本（默认 ci.py）
      targets: ${{ github.event.inputs.targets || 'all' }}
      relay: ''        # '' = quick tunnel；或 wss://relay.example.com/ws
    secrets: inherit
```

**`ci.py`** —— 声明一个由 `Task` 组成的 `Plan` 并运行。最小示例：

```python
from gharunner import AsyncOrchestrator
from gharunner.plan import Plan, Task, Job

def build_plan() -> Plan:
    plan = Plan()
    plan.add(Task("hello", os="ubuntu-latest", jobs=(
        Job("say", kind="shell", shell="echo hello from $(uname -srm)"),
    )))
    # preset 是一个可按名字 dispatch 的「运行集」
    plan.preset("all", ["hello"])
    return plan

async def main() -> int:
    plan = build_plan()
    async with AsyncOrchestrator.from_env() as o:   # GHA_CONTROL 由工作流设置
        results = await plan.run(o)                 # targets 来自 GHA_TARGETS
    return 0 if all(r.ok for r in results.values()) else 1

if __name__ == "__main__":
    import asyncio, sys
    sys.exit(asyncio.run(main()))
```

可直接跑的样例见
[`gha-runner/examples/business-repo/`](https://github.com/easydev-org/gha-runner/tree/main/examples/business-repo)；
完整的 `Task`/`Job` API（`kind=shell|python|node|pip|docker|oci|file|…`、`needs`、`repeat`、`upload`、
preset、capability）见
[`gharunner` SDK](https://github.com/easydev-org/gha-runner/tree/main/sdk/gharunner)。

---

## 8. 触发并查看

在业务仓库的 **Actions** 页 → `ci` 工作流 → *Run workflow*，选 `targets`（`all`、某个 preset 名、或
某个 task 名）。或用 CLI：

```sh
gh workflow run ci.yml -R your-org/your-repo --ref main -f targets=all
```

查看：

```sh
# GitHub 自己的视图（始终可用）：
gh run list -R your-org/your-repo --workflow ci.yml --limit 1
gh run view <run-id> -R your-org/your-repo --log

# 或者用共享 relay（§6B），从 ghactrl CLI 实时看（不必等 GitHub 的 job 日志）：
ghactrl-cli task watch --job <jobname> --server wss://relay.example.com/ws
```

---

## 9. 单独使用 CLI（实时控制台）

除编排外，ghactrl 也能从你的机器**实时驱动一个**正在运行的 job —— 适用于「控制台」workflow
（一个专门的 job，内容就是 `checkout` + ghactrl action）。

```sh
# 安装 CLI（release 资产，或 `make build-cli`）
ghactrl-cli config set server https://relay.example.com
ghactrl-cli config set github_token ghp_xxx      # 对目标仓库有 Actions:write
ghactrl-cli config set name  agent-A
ghactrl-cli config set email agent-A@users.noreply.github.com
mkdir -p ~/.config/ghactrl && printf '%s' '<operator key>' > ~/.config/ghactrl/key && chmod 600 ~/.config/ghactrl/key

ghactrl-cli register                              # 注册显示身份（一次）
ghactrl-cli install-workflow                      # 写 .github/workflows/console.yml（checkout + action）
ghactrl-cli target add mysite --repo org/site --workflow console.yml --ref main
ghactrl-cli dispatch --target mysite --job myjob --user agent-A
ghactrl-cli operator --job myjob --exec "uname -a"   # 跑一行并打印输出
ghactrl-cli operator --job myjob                     # 交互式
ghactrl-cli run --job myjob --line "make -j8 2>&1"   # 异步：立刻返回一个 job id
ghactrl-cli task ls --job myjob
ghactrl-cli task logs --job myjob --id j1
```

控制台 workflow 必须声明 dispatch 输入 `jobname`、`secret`、`server`（必需）和
`os`、`proxy-target`、`max-runtime`（可选）—— 见
[`action/examples/console-one.yml`](action/examples/console-one.yml)。action 以**前台**运行 agent，
所以那一步**就是**控制台。

完整命令列表见本文件末尾。

---

## 9a. 沙箱与 `debug=true`（驻留型 runner）

**沙箱** = 一个你保留下来、标记为 `idle` 的普通控制台 runner —— 任意托管 OS/arch 的一次性机器，随时可操控：

```sh
# 一条命令：派发一个驻留 runner、等 agent 上线、标记 idle、打印 jobname
ghactrl-cli sandbox --os linux/amd64 --target mysite      # 或 --repo R --workflow W
# -> 打印 jobname（同时输出到 stdout，故：j=$(ghactrl-cli sandbox --os macos/arm64 ...)）

ghactrl-cli run --job <jobname> --line "sw_vers; uname -a"  # 操控它 —— 无需 attach
ghactrl-cli task ls --job <jobname>
ghactrl-cli ps                                               # 所有在线 runner + 状态
```

`--os` 接受 `linux/amd64`（ubuntu）、`linux/arm64`、`windows/amd64`、`windows/arm64`、`macos/arm64`、
`macos/amd64`，或任意自托管标签。`--runtime 秒` 限定驻留时长。

`ghactrl-cli ps` 显示 relay 注册表里每个在线 runner 的**状态机**：

| 状态 | 含义 |
|---|---|
| `running` | agent 已连（可能有 task 在跑） |
| `idle` | agent 已连但**没有 task 在跑** —— 沙箱，或 debug 保留的失败现场 |
| *（不存在）* | runner 已断开（= stopped） |

每条命令都自行拨号到 agent —— **没有 `attach`**；直接 `run --job … --line …`。

**`debug=true`**：dispatch 你的 `ci` 时置 debug，则**失败**的 task 其 runner 会保留为 `idle`（成功的 task
仍正常结束并清理）。随后进现场排查：

```yaml
# ci.yml 的 `with:`（或 workflow_dispatch 输入）
      debug: true
```

```sh
ghactrl-cli ps                      # 失败的 runner 显示 state=idle
ghactrl-cli run --job <jobname> --line "cat /tmp/build.log | tail -50"
```

（debug 保留的 runner 仅在用**共享 relay**（`relay: wss://…`）时才能存活；quick-tunnel 模式下编排器的
隧道随 run 结束而消失。）

---

## 10. 排错

| 现象 | 原因 / 修复 |
|---|---|
| `Could not create token: ... app not installed` | App 没装到组织，或 `RUNNERS_APP_ID` / `RUNNERS_APP_PRIVATE_KEY` 不对（[§4](#4-创建-github-app用于跨仓-dispatch)、[§5](#5-把-app-的变量和-secret-放到组织)） |
| dispatch 子 run 报 `Resource not accessible by integration` | App 对 `gha-runner` 没有 **Actions: write**，或没作用到它 |
| 拉 OCI 产物报 `manifest 404` | App/仓库没有 **Packages** 权限，或该 tag 从未发布 |
| 子 runner 一直不出现 | App token 访问不到 `gha-runner`，或子工作流名/ref 不对 |
| `orchd did not come up` | `ghactrl_version` 那个 release 里没有 `ghactrl-orchd-linux-amd64` 资产（检查 release） |
| 运行卡在 spawn/wait | 超长运行时 App token 过期 —— 单次运行控制在 ~1 小时内，或拆分 |
| `entry 'ci.py' not found` | `ci.yml` 里的 `path`/`entry` 没指到你的 `ci.py` |

---

## 命令（CLI）

```
config set <server|github_token|name|email> <value>
config show
target add <alias> --repo R --workflow W [--ref main] [--os LABEL]
target ls
register [--name N --email E --avatar U]
install-workflow [--dir REPO] [--name console.yml] [--force]
dispatch --job J [--user U] [--target T | --repo R --workflow W] [--os LABEL] [--server S] [--token T] [--input K=V ...]
operator --job J [--exec L] [--setproxy TARGET] [--server S]
run --job J --line L [--lang LANG --file F] [--env K=V ...] [--cwd D] [--wait] [--server S]
task ls|get|kill|logs --job J [--id ID] [--server S]
task watch --job <prefix> [--server S]        # 整条编排的实时表：所有子 runner 及其 job（需共享 relay）
sandbox --os linux/amd64 [--target T] [--runtime SEC]   # 派发一个驻留 idle runner；打印 jobname
ps                                             # 在线 runner 及状态（running|idle）
```

每个 flag 都会在当次运行中覆盖配置文件。

---

## 说明

- 你注册的 `name`/`email` 只是 job 的 git 署名与显示的**标签**；安全边界是 operator key。
- `jobname` 必须未被占用；dispatch 会拒绝重复，避免两个控制台冲突。它同时是代理的公开子域。
- **relay 是内存态**：secret、job、jobname 都存在 relay 进程里；重启会丢掉在途控制台（用新 jobname 重
  dispatch）。
- 编排**不读**任何长期 PAT：只有 App token（每次运行铸造）+ 调用方的 `GITHUB_TOKEN`。
