# PushGo

PushGo 是用 Go 编写的单机自动部署工具。将代码推到业务仓库的 `master`，GitHub 通过 HTTPS 通知你的 Linux 服务器。PushGo 核对提交、测试并构建镜像，切换已通过检查的版本，最后按需发送飞书通知。默认通过 Webhook 拉取 Git 仓库，也可让 [GitHub 托管的工作流仅投递私有源码](docs/source-delivery.md)。两种方式均在目标服务器测试和发布。

```text
GitHub push ──HTTPS──▶ Nginx ──/github──▶ gateway :9191
                                             │ 已签名事件
本机 CLI ─── 管理 socket ──────────────▶ worker ──▶ SQLite / Git / Docker / 飞书
                                             │ 写入当前版本
业务请求 ──HTTPS──▶ Nginx ──▶ gateway :18080 ──▶ 应用容器的回环端口
```

一个二进制文件提供 `serve`、`worker` 和管理命令。只有 worker 需要操作 Docker。网关只能访问非敏感配置、Webhook 密钥和只读的路由目录。公网没有部署、回滚或执行命令的接口。

> **权限提示**　[默认 Compose 配置](compose.yaml) 给 worker 挂载了 Docker 套接字。控制常规 rootful Docker 的进程具有宿主机管理员级别的能力，见 [Docker 安全说明](https://docs.docker.com/engine/security/#docker-daemon-attack-surface)。只接入可信仓库和受保护的发布分支。希望避免向容器挂载该套接字时，可以在宿主机运行 [systemd worker](deploy/README.md)，网关仍可独立放进 Docker。

## 用 Docker Compose 启动

在目标 Linux 服务器上准备 Docker Engine、Buildx、Compose v2 和负责 HTTPS 的 Nginx。以下命令在 PushGo 仓库根目录运行。示例端口均绑定到 `127.0.0.1`，请先确认未被占用。

```sh
git clone --branch master https://github.com/xiaochoupy/PushGo.git
cd PushGo
docker build --target worker -t pushgo:bootstrap .
docker run --rm --network none --user "$(id -u):$(id -g)" \
  -v "$PWD:/setup" pushgo:bootstrap init -c /setup/config.yaml
```

初始化创建 [config.yaml](deploy/config.example.yaml) 和包含随机密钥的 `webhook.env`，拒绝覆盖现有配置。将配置里的 `demo` 换成要发布的项目。先准备业务仓库的 Dockerfile，应用应在容器内监听 `0.0.0.0`，健康检查直接返回 HTTP 2xx。

| 字段 | 如何填写 |
| --- | --- |
| `name` | 在这台主机上唯一的项目名，用小写字母开头，可以包含数字和短横线 |
| `repo_id` | GitHub 仓库的数字 ID，可用 `gh api repos/OWNER/REPO --jq .id` 获取 |
| `repo`、`branch` | 固定 GitHub HTTPS 或 SSH 地址和发布分支，默认 `master`。私有仓库见[凭据配置](deploy/README.md#私有仓库和运行时变量) |
| `dockerfile` | 相对于业务仓库根目录的 Dockerfile，构建上下文为该次提交归档 |
| `test_target` | 可选。先构建 Dockerfile 中的测试阶段，例如 `test`。失败时不会发布 |
| `env_file` | 可选。worker 可读的绝对路径，传给应用运行时。不要放在仓库里 |
| `network` | 可选，额外加入由管理员预先创建的 Docker 网络。适合连接本项目的私有数据库，仅允许受信任的应用使用 |
| `port`、`health` | 应用容器端口和检查路径，例如 `8080`、`/health`。静态站点参考 [examples/static](examples/static)，使用 `80`、`/` |
| 项目 `listen` | Nginx 所连的固定本机地址，每个项目独立，例如 `127.0.0.1:18080` |
| 顶层 `listen` | Webhook 的本机地址，默认 `127.0.0.1:9191` |

```sh
docker compose config --quiet
docker compose build
docker compose run --rm --no-deps worker doctor
docker compose up -d --wait
curl -i http://127.0.0.1:9191/ready
docker compose exec -T worker pushgo status
```

`/ready` 返回 204 表示网关能连接 worker。默认每 5 分钟核对一次远端分支，即使尚未配置 Webhook，也可能自动首次部署。只想手动试运行时，先设 `reconcile: 0s` 并暂不启用 GitHub 回调。

## 接入 GitHub 和飞书

1. 将 [Nginx 片段](deploy/nginx.conf.example) 分别放到对应的 HTTPS 虚拟主机，检查并重载 Nginx。仅将 `/github` 转到 9191。原有站点已有 `location /` 时，另选业务域名或整合现有配置。
2. 在业务仓库的 Settings → Webhooks 添加 `https://你的回调域名/github`，选择 `application/json`、仅 push 事件并启用证书校验。Secret 填 `webhook.env` 中等号右侧的值。当前实例的多个项目共用这个密钥。
3. GitHub 的 ping 和不匹配的事件返回 204。符合仓库 ID 及分支的 push 在持久化后返回 202 和任务编号。错误签名返回 401。详见 [GitHub 签名文档](https://docs.github.com/en/webhooks/using-webhooks/validating-webhook-deliveries)。
4. 可选。在本机 `.env` 中设置 `PUSHGO_FEISHU_URL`，机器人启用签名校验时同时填写 `PUSHGO_FEISHU_SECRET`。重新创建 worker 使其生效。详见[飞书自定义机器人](https://open.feishu.cn/document/client-docs/bot-v3/add-custom-bot?lang=zh-CN)。将两个环境文件权限设为 0600，`webhook.env` 仅放 Webhook 密钥。

## 日常操作

如果直接安装了二进制，可将下方 `pg` 换成 `pushgo`。`deploy` 和 `rollback` 都是异步入队，最终结果以 `history` 和 `logs` 为准。

```sh
pg() {
  docker compose exec -T worker pushgo "$@"
}
pg list
pg deploy demo
pg status demo
pg history demo
pg logs 1
curl -i http://127.0.0.1:18080/health

pg pause demo
pg rollback demo
pg resume demo
```

- 推送按投递 ID 和提交号去重。同一项目串行执行，构建前和切换前都核对远端分支或最新的已验证投递。`superseded` 表示任务已过期、已暂停或目标版本已在线。
- 每个版本用独立的 Compose 项目，可包含 Web、API 和后台任务等多个服务，端口仅发布到回环地址。worker 用可信模板生成运行配置，不执行业务仓库的 Compose 文件。候选实例通过健康检查后，网关切换路由，再通过网关校验响应和 `X-PushGo-Revision`。这一步不检查外层的 DNS、TLS 或 Nginx。
- 构建失败保留当前版本。切换后检查失败会恢复旧路由并复查。手动回滚使用上个成功镜像，无需重新构建，自动发布保持暂停。修好分支后再 `resume`，否则可能再次发布故障提交。
- 默认保留最近 3 个成功构建的镜像，同时保护当前和上一版本。回滚只覆盖应用镜像，环境文件、外部数据和数据库迁移需单独管理。
- 飞书卡片显示提交者、提交摘要、分支与发布结果，附提交、工作流和仓库链接。可用 worker 的 `PUSHGO_REPORT_DIR` 和 `PUSHGO_REPORT_URL` 配置只读 HTML 记录目录及对应的 HTTPS 地址。记录只包含阶段摘要，持有链接即可查看，应限制目录访问、关闭列表并定期清理。未配置时工作流链接指向仓库的 Actions 页面。
- 飞书发送失败后分别等待 10 秒、60 秒、300 秒重试，不重新部署。`logs` 记录阶段、镜像 ID 和结果，不保存原始构建输出或凭据。

## 适用范围和验证

面向一台 Linux 服务器上的 HTTP 服务和同一仓库中的配套进程。静态前端也用镜像交付。暂不处理任意宿主机脚本、跨仓库编排、Git LFS、子模块、数据库迁移及旧连接排空。一个 Docker 引擎使用一套 PushGo 状态目录，避免同名项目冲突。升级时保留 `state` 卷、镜像及配置，避免使用 `docker compose down -v`。

开发环境使用 Linux、Go 1.26。集成测试仅在显式启用后运行，会在本地 Docker 创建临时项目和镜像，用临时 Git 仓库验证两次发布和一次回滚。

```sh
go vet -tags integration ./...
CGO_ENABLED=0 go test ./...
PUSHGO_INTEGRATION=1 go test -tags integration -run '^TestDockerLifecycle$' -count=1 -v .
CGO_ENABLED=0 go build -trimpath -o dist/pushgo .
```

更多细节见 [Linux 安装与运维](deploy/README.md) 和 [最初的 CI/CD 设计草案](docs/design.md)。
