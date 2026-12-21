# AGENTS.md

这是个人的 GPT-Load 中转站（fork 自 tbphp/gpt-load），不是团队生产系统。目标只有一个：**快速实现、快速迭代**。流程越少越好，不要自己加步骤。

## 项目事实

- 仓库：本目录，GitHub `wonderyuan/gpt-load`，分支 `main`。合并上游时保留本仓库的定制。
- 生产：`ssh aliyun`，目录 `/opt/gpt-load`（compose，`.env` 里的 `GPT_LOAD_IMAGE` 钉住镜像），对外 `https://ai.yuanundo.top`。
- 海外上游经服务器上的 mihomo 代理出去，GPT-Load 用的组叫 `GPT-Load Singapore`。
- 干活的 AI 自己的模型请求多半也走这个中转站。

## 一次改动

1. 改代码，只改要改的地方。
2. 跑和改动直接相关的现有测试：`go test ./internal/<包>/ -run <测试名>`。
3. 提交到 `main`。
4. `deploy/aliyun/release.sh`。一条命令完成构建、打镜像、预演、上线、健康检查，起不来自动回滚，约 3 分钟。
5. 看结果：界面，或接口（见下）。然后汇报，三五句话：改了什么、现在什么状态。

## 不要做

- 不为改动写新测试，不补测试脚手架，不跑全量测试、vet、lint、代码复查。改动对不对，靠第 5 步看真实结果。
- 不读数据库行来判断功能有没有生效。接口和界面返回什么，用户看到的就是什么；数据库行只是实现细节。
- 不因为“看着没生效”就重建、重发。先用接口确认确实不对，再改代码。
- 不现场摸索怎么打镜像、备份、切换。发布只有 `release.sh` 一条路，不要手工改 `.env` 换镜像，不做交付清单、哈希清单、证据目录、验收窗口。
- 不把 `.env`、容器环境变量、密钥打印到输出里。
- 不用 Python、sqlite3 或任何别的进程打开线上数据库，只读也不行。线上正在写的时候被外部读取，进程会 SIGBUS 崩溃（10-27、10-28、12-20 各一次）。要线上数据就先 `docker pause` 容器再复制文件，或者停服后复制。`release.sh` 已经是这么做的。

## 两条底线

- `release.sh` 切换前会把新版本在生产数据的副本上启动一次、重启一次。这一步不能跳过：中转站一挂，你自己就没法修、没法回滚（2026-12-20 因此断了 22 分钟）。
- 上线后发现不对，`deploy/aliyun/release.sh rollback` 回到上一个镜像。会丢数据的操作（删密钥、删数据、手工改库）先问用户。

## 会改持久化状态的改动

额度、密钥、数据库迁移这类改动，上线前先在预演实例上操作一遍：

```sh
deploy/aliyun/release.sh rehearse   # 构建并留一个跑在生产数据副本上的实例（无外网）
# 在它上面调接口、重启，确认没问题
deploy/aliyun/release.sh stop       # 用完删掉
deploy/aliyun/release.sh            # 正式上线
```

## 查接口

管理接口的密钥就是容器里的 `AUTH_KEY`。在容器里调，密钥不会出现在输出里：

```sh
ssh aliyun docker exec gpt-load-private-gpt-load-1 sh -c \
  'wget -q -O - --header "Authorization: Bearer $AUTH_KEY" http://127.0.0.1:3001/api/access-keys'
```

预演实例把容器名换成 `gpt-load-rehearsal`。

## 请求失败先看错误码

- `upstream_connect_failed`（比如 `TLS handshake: EOF`）是连不上上游，和额度无关。先看代理：`ssh aliyun journalctl -u mihomo.service -n 50`。机场换节点后，要同步改 `/etc/mihomo/config.yaml` 里 `GPT-Load Singapore` 的 `filter`，再热重载。
- `access_key_cost_limit_exceeded` 才是额度用完。
