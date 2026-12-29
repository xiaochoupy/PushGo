# 私有仓库源码投递和多服务发布

无法为私有仓库配置只读部署密钥时，可让 GitHub 托管的 Actions 负责向服务器传递源码。工作流只读取指定提交并投递归档。测试、构建、容器管理、切流和通知都由服务器执行。原有 Webhook 项目可以继续使用。

## 配置服务器

在项目配置中增加下列字段，示例项目名为 `demo`。只需要源码投递时可以省略 `services`。只需要多服务时可以省略 `actions`。

```yaml
    actions:
      workflow: deliver.yml
      audience: https://deploy.example.org/pushgo/source/demo
    services:
      - name: api
        target: api
        env_file: /etc/pushgo/demo/api.env
        network: demo-data
      - name: worker
        target: worker
        env_file: /etc/pushgo/demo/worker.env
        network: demo-data
```

项目的 `repo` 须使用 GitHub 返回的大小写，`repo_id` 使用仓库数字 ID。让 HTTPS 代理仅转发 `POST /pushgo/source/demo` 到网关，保留请求路径、Authorization 和请求正文，设置 8 MiB 请求上限。请勿记录身份令牌。worker 需要通过 HTTPS 读取 GitHub 的 OIDC 公钥。启用后，该项目忽略原有 Webhook，首次投递前不拉取代码。

最后一个 Dockerfile 阶段是 `app`，唯一向本机发布端口。附加服务分别构建指定的阶段，按服务名互访。所有容器共用该版本的私有网络，只有指定了 `network` 的服务加入对应的外部网络。多服务使用支持 `env_file.format: raw` 的 Compose、只读根目录、可写的 /tmp 和 1 GiB 内存上限。为每个镜像定义 HEALTHCHECK。切换期间两个版本可能并存，执行队列写入的进程应通过数据库锁等方式协调。

## 配置业务仓库

将以下工作流放入 `.github/workflows/deliver.yml`，按实际情况修改分支和 TARGET。发布分支和工作流文件均应限制写权限。GitHub 签发的身份令牌将源码摘要纳入受众，服务器依赖受信任的工作流按提交归档。令牌无法保证被篡改的工作流仍会按约定打包。

```yaml
name: Deliver source to PushGo

on:
  push:
    branches: [master]

permissions:
  contents: read
  id-token: write

concurrency:
  group: deliver-demo-master
  cancel-in-progress: false

jobs:
  transfer:
    name: Transfer source only
    runs-on: ubuntu-latest
    timeout-minutes: 5
    steps:
      - name: Check out the exact commit
        uses: actions/checkout@34e114876b0b11c390a56381ad16ebd13914f8d5
        with:
          fetch-depth: 1
          persist-credentials: false
          submodules: false
      - name: Deliver archive with a short-lived GitHub identity
        shell: bash
        env:
          TARGET: https://deploy.example.org/pushgo/source/demo
        run: |
          set -euo pipefail
          test "$(git rev-parse HEAD)" = "$GITHUB_SHA"
          file="$RUNNER_TEMP/source.tar"
          git archive --format=tar --output="$file" "$GITHUB_SHA"
          digest=$(sha256sum "$file" | cut -d' ' -f1)
          title=$(git show -s --format=%s "$GITHUB_SHA" | cut -c1-360 | base64 -w0)
          identity=$(curl -fsS --retry 2 --max-time 20 --get \
            --data-urlencode "audience=$TARGET#sha256=$digest" \
            -H "Authorization: bearer $ACTIONS_ID_TOKEN_REQUEST_TOKEN" \
            "$ACTIONS_ID_TOKEN_REQUEST_URL" | jq -er .value)
          echo "::add-mask::$identity"
          curl --fail-with-body --silent --show-error --max-time 45 --retry 2 \
            -H "Authorization: Bearer $identity" -H "Content-Type: application/x-tar" \
            -H "X-PushGo-Subject: $title" --data-binary "@$file" "$TARGET"
```

worker 使用 [GitHub OIDC](https://docs.github.com/en/actions/reference/security/oidc) 核对签发方、有效期、受众、仓库、分支、工作流、提交、事件和运行环境。仅接收来自 GitHub 托管环境的 push 事件，归档只接受常规文件和目录。禁止符号链接、特殊文件、.git 和越界路径。未压缩归档和展开大小各限 8 MiB。

HTTP 202 代表已接收。用 `pushgo status demo`、`pushgo history demo` 和 `pushgo logs ID` 查看实际发布结果。服务器按工作流 run_number 忽略迟到的旧投递，重命名或重建工作流时要考虑计数重置。协调和手工发布使用最近收到并核验的源码。若上传失败，重跑最新一次工作流。已验证的线上版本在 `state/projects/demo/current`，包含源码目录 `src`、提交号 `revision`、Compose 描述和镜像摘要。保留持久化状态目录以支持恢复。
