# 在 Linux 主机运行 PushGo

如果只想用 Docker Compose，直接按[快速开始](../README.md)操作。这里介绍另一种安装方式，方便已有 Nginx、Git 和 Docker 的服务器单独管理 worker。

## 安装本机 worker

以下示例适用于使用 systemd 且已安装 Git、Docker Engine、Buildx 和 Compose 插件的 Linux 主机。假设使用新的专用账户 `pushgo`，请先确认同名账户和目录没有其他用途。从 PushGo 仓库根目录执行。

```sh
docker build --target binary --output type=local,dest=dist .
sudo install -m 0755 dist/pushgo /usr/local/bin/pushgo
sudo useradd --system --user-group --no-create-home --home-dir /var/lib/pushgo --shell /usr/sbin/nologin pushgo
sudo install -d -m 0755 /etc/pushgo
sudo pushgo init
sudoedit /etc/pushgo/config.yaml
sudo install -m 0644 deploy/pushgo-worker.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now pushgo-worker
sudo pushgo status
```

[worker 单元](pushgo-worker.service) 由 systemd 赋予 `docker` 附加组权限。加入该组即能控制相应的 Docker 引擎，请限制对服务文件、配置、CLI 和发布分支的写权限。若已有独立的 [rootless Docker](https://docs.docker.com/engine/security/rootless/) 引擎，应让 worker 使用相应运行账户和 Unix 套接字，并移除不需要的 `SupplementaryGroups=docker`。

- `/etc/pushgo/config.yaml` 仅存放非敏感配置，网关需要可读。`/etc/pushgo/webhook.env` 仅存放 Webhook 密钥，权限 0600。可在同目录单独创建 0600 的 `worker.env` 配置飞书地址和签名密钥，只有 worker 读取。
- `/var/lib/pushgo` 是专用的私有目录，权限 0700，含 SQLite、管理 socket、Git 缓存及生成的发布文件。`/run/pushgo` 只保存事件 socket 和网关读取的路由。
- 默认每隔 5 分钟核对远端分支。准备阶段可先将 `reconcile` 设为 `0s`，等网关、凭据和应用配置全部就绪后再启用。
- 不要同时启动本机 worker 和管理同批项目的容器 worker。网关也只选下列一种。

## 选择网关运行方式

### 由 systemd 运行

```sh
sudo install -m 0644 deploy/pushgo-gateway.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now pushgo-gateway
curl -i http://127.0.0.1:9191/ready
```

[网关单元](pushgo-gateway.service) 使用动态用户。日常通过 `sudo pushgo status`、`sudo pushgo history demo` 和 `sudo pushgo logs 1` 查询。排查启动问题可使用 `sudo journalctl -u pushgo-worker -u pushgo-gateway -n 100`。

### 只将网关放进 Docker

先启动上面的 worker，让它创建运行目录。在 Linux 宿主机执行以下命令。网关使用只读文件系统，不需挂载宿主机 Docker 套接字、Git 凭据或私有状态目录。

```sh
docker build --target gateway -t pushgo:gateway .
sudo docker run -d --name pushgo-gateway --restart unless-stopped \
  --network host --read-only --cap-drop ALL --security-opt no-new-privileges \
  --env-file /etc/pushgo/webhook.env \
  --mount type=bind,source=/etc/pushgo/config.yaml,target=/etc/pushgo/config.yaml,readonly \
  --mount type=bind,source=/run/pushgo,target=/run/pushgo,readonly pushgo:gateway
curl -i http://127.0.0.1:9191/ready
```

按 [Nginx 示例](nginx.conf.example) 接入现有证书和 HTTPS 站点。发布过程中网关原子读取新的路由，worker 不改 Nginx 文件，也不调用 sudo。应用和 Webhook 均使用回环地址，Nginx 需能访问这些端口。

## 私有仓库和运行时变量

私有仓库可以用 `git@github.com:OWNER/REPO.git` 和 GitHub [只读部署密钥](https://docs.github.com/en/authentication/connecting-to-github-with-ssh/managing-deploy-keys)。准备只用于该服务的 SSH 目录，内含部署私钥与核实过的 `known_hosts`，私钥权限 0600。不要挂载个人的整个 SSH 目录。宿主机模式将它放在 `/var/lib/pushgo/.ssh`，所有者为 `pushgo`。

全容器模式可在仓库根目录增加本机专用的 `compose.override.yaml`。下例假设已准备好两个绑定源路径。`config.yaml` 内的 `env_file` 要填写 worker 容器内的绝对路径。

```yaml
services:
  worker:
    volumes:
      - /etc/pushgo/ssh:/root/.ssh:ro
      - /etc/pushgo/demo.env:/etc/pushgo/demo.env:ro
```

应用变量经 Compose 注入运行中的容器。构建参数不包含生产环境文件、飞书密钥或 Webhook 密钥。仓库里的文件会参与 Git 归档，禁止提交敏感文件。不要把未经审查的 Dockerfile 或第三方推送接入高权限构建环境。

## 日常维护

- 运行 `doctor` 会检查 Git、Docker、Compose、Buildx、密钥格式、应用环境文件及目标分支可读性。它不会向真实飞书机器人发测试消息。宿主机上调用时要使用与 worker 相同的环境、账户和组权限。
- 超时默认值为整个任务 15 分钟、单次健康检查阶段 60 秒。候选实例和旧实例在切换期间可能同时运行。需要独占任务、持久卷或数据库迁移的服务请另行设计发布策略。
- `rollback_failed` 表示旧版本无法确认，自动发布将暂停。先检查路由、应用容器和 `logs`，排除故障后再恢复。失败的同一提交不会被定时任务无限重试，可用 `deploy` 手动重试。
- 修改配置或密钥后需重启相关 systemd 单元，容器模式使用 `docker compose up -d --force-recreate`。旧镜像回滚依赖原有端口、环境文件及健康检查配置，避免在同一次更新中修改这些约定。
- 重启 worker 时它会逐个启动并检查记录的当前版本，恢复路由，将未完成任务记为中断。当前镜像丢失或无法恢复可能阻止整个 worker 启动。排查时先检查服务日志，保留状态数据和已知可用镜像。
- 备份时等待任务结束，停止 worker 后复制完整状态目录或 `state` 卷，另行备份配置、凭据和所需镜像。不要清理未在运行但仍用于回滚的镜像。`keep` 只管理 PushGo 生成的发布镜像和目录，不管理构建缓存、SQLite 历史或 Git 缓存。
- 正式部署目标为原生 Linux。在 Docker Desktop 的某些环境中，测试容器需要通过 `backend_host: host.docker.internal` 访问发布在本机的端口。该选项只影响到应用容器的访问，不改变入口监听地址。集成测试对应的开关为 `PUSHGO_TEST_DESKTOP=1`。
