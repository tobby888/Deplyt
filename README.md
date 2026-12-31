# Deplyt

Deplyt 是 PhotoLib 的自动化部署平台。控制台跟随 PhotoLib 当前生效的自定义或定时图标，使用 PhotoLib 账号登录。获得授权的成员可以触发 GitHub Actions、部署指定 OSS 制品和查看发布记录。管理员可以管理访问权限、回滚 OSS 归档并查看仓库活动和安全告警。

## 安装到生产机（支持同机直连或独立中转机）

使用 Go 1.26 和 Node 22.12 或更新的 Node 22 构建。Svelte 的 HTML、CSS 和 JS 已嵌入 Go 可执行文件。GitHub Actions 的 Build 工作流也提供 `deplyt-linux-amd64` 产物。

```sh
npm --prefix frontend ci
npm --prefix frontend run build
CGO_ENABLED=0 go build -trimpath -o deplyt .
```

推荐直接与 PhotoLib（Photowarehouse）部署在同一台生产机上（默认 `PRODUCTION_DEPLOY_MODE=local`，直接执行本机命令，无需配置 SSH）：

```sh
sudo install -d -m 0755 /opt/deplyt
sudo install -m 0755 deplyt /opt/deplyt/deplyt
sudo install -o root -g root -m 0600 .env.example /opt/deplyt/.env
sudoedit /opt/deplyt/.env
sudo install -m 0644 deplyt.service /etc/systemd/system/deplyt.service
sudo systemctl daemon-reload
sudo systemctl enable --now deplyt
curl -fsS http://127.0.0.1:8080/healthz
```

若仍需将 Deplyt 部署在独立的远程中转机，可将 `.env` 中的 `PRODUCTION_DEPLOY_MODE` 设为 `ssh` 并填写下述 `PRODUCTION_SSH_*` 项，同时将 `deplyt.service` 中的 `User`/`Group` 改回 `deplyt` 并启用 `NoNewPrivileges=true`。

`/opt/deplyt/.env` 在启动时读取，修改后执行 `sudo systemctl restart deplyt`。其中 `.env` 的初始化命令仅首次安装时执行。

| 配置 | 用途 |
| --- | --- |
| `DEPLOY_TOKEN` | 部署接口令牌。可用 `openssl rand -hex 32` 生成，和 Actions Secret 使用同一个值。 |
| `ECI_DEPLOY_TOKEN` | 可选。PhotolibECI 发布专用令牌，至少 32 个字符且无空白，必须与 `DEPLOY_TOKEN` 不同。留空时关闭 ECI 发布入口。 |
| `DEPLOY_LISTEN_ADDR` | 监听地址，默认 `127.0.0.1:8080`，供同机 HTTPS 反向代理使用。 |
| `PRODUCTION_DEPLOY_MODE` | 生产执行模式：`local`（同机直接执行本机命令，未填 `PRODUCTION_SSH_HOST` 时的默认值）或 `ssh`（远程 SSH 中转机）。 |
| `PRODUCTION_DEPLOY_DIR` | PhotoLib 生产安装目录，默认 `/opt/Photolib`。 |
| `PRODUCTION_USE_SUDO` | 可选，仅 `local` 模式生效。若以非 `root` 用户运行 Deplyt 且配置了免密 `sudo`，可设为 `true`。 |
| `PRODUCTION_SSH_HOST` | 仅 `ssh` 模式必填。生产机 IP。 |
| `PRODUCTION_SSH_PORT` | 仅 `ssh` 模式使用。生产机 SSH 端口，默认 `22`。 |
| `PRODUCTION_SSH_USER` | 仅 `ssh` 模式使用。生产部署用户，默认 `root`。 |
| `PRODUCTION_SSH_PASSWORD` | 仅 `ssh` 模式必填。生产机 SSH 密码。用单引号保留 `$`、`#` 等字符。 |
| `PRODUCTION_SSH_HOST_KEY` | 仅 `ssh` 模式必填。生产机 SSH host 公钥整行，握手固定校验该公钥。 |
| `OSS_BUCKET` | PhotoLib 当前使用的私有 Bucket。 |
| `OSS_REGION` | Bucket 所在地域，例如 `cn-hangzhou`。 |
| `OSS_PRODUCTION_ENDPOINT` | 生产机（以及同机模式下的 Deplyt 服务端）访问 OSS 时使用的 HTTPS 地域 Endpoint，例如 `https://oss-cn-hangzhou-internal.aliyuncs.com`。填不含 Bucket 名的地址。留空时使用 `OSS_REGION` 对应的普通公网 Endpoint。 |
| `OSS_ACCESS_KEY_ID`、`OSS_ACCESS_KEY_SECRET` | Deplyt 专用 RAM 凭据，仅需访问 `deplyt/photolib/*` 前缀。 |
| `OSS_ECS_RAM_ROLE` | 在阿里云 ECS 上部署时，可填实例绑定的 RAM 角色名。SDK 自动取得并更新临时凭据。此模式无需填写 AccessKey。 |
| `DEPLYT_PUBLIC_URL`、`PHOTOLIB_PUBLIC_URL` | Deplyt 和 PhotoLib 的 HTTPS 源地址，例如 `https://deploy.example.com`，带非默认端口时需填写端口。 |
| `IDP_PUBLIC_URL`、`IDP_CLIENT_ID`、`IDP_CLIENT_SECRET` | PhotolibIdp 统一认证中心的 HTTPS 源地址、应用 Client ID（默认 `deplyt`）与密钥。配置后通过 PhotolibIdp 完成单点登录与访问准入控制。 |
| `DEPLOY_ADMIN_PHOTOLIB_ID` | 指定可通过登录取得 Deplyt 管理权限的用户数字 ID（PhotolibIdp 的系统管理员默认具备管理权限）。 |
| `DEPLYT_SSO_SECRET` | 兼容旧版 PhotoLib 管理员单点登录的密钥。 |
| `DEPLOY_EMERGENCY_PASSWORD_HASH` | 可选的应急管理员密码哈希。使用 Deplyt 的密码生成命令配置。 |
| `GITHUB_TOKEN` | 仅在 Deplyt 后端使用，限定到 `tobby888/Photolib` 的细粒度 PAT。 |
| `GITHUB_ACTIONS_TOKEN` | 限定到 PhotoLib 仓库、具有 `Actions: write` 权限的细粒度 PAT。启用控制台的手动工作流。 |
| `DEPLOY_STATE_DIR` | 本地部署记录与访问权限目录。systemd 默认使用 `/var/lib/deplyt`，手动运行默认使用当前目录的 `data/`。配置 OSS 归档凭据后，Deplyt 会在启动时自动从 OSS 同步重建本地记录，并持续将最新状态镜像备份到 OSS。 |
| `MAIL_SERVICE_URL`、`MAIL_SERVICE_TOKEN` | 可选。PhotolibMail 统一邮件服务的内网基地址（如 `http://127.0.0.1:8092`）与为 Deplyt 签发的 API Token。配置后在部署成功、版本切换/回滚成功时异步发送邮件通知（自动套用 PhotolibMail 中的 `deplyt.deploy.succeeded` / `deplyt.switch.succeeded` 模板，发送失败不影响部署结果）。 |
| `DEPLOY_NOTIFY_EMAILS`、`DEPLOY_NOTIFY_OPERATOR` | 可选。部署/切换成功通知的固定收件邮箱列表（逗号分隔），以及是否自动一并通知触发切换/回滚的操作管理员本人（默认 `true`）。 |

## OSS 归档、自动状态同步、双模式切换与回滚

配置 OSS 归档凭据后，GitHub Actions 会先向 Deplyt 申请传输加速（边缘）端点的预签名上传 URL 并直接上传到私有 OSS；随后通知 Deplyt 从 OSS（同机模式直走内网 Endpoint）读取产物、自动计算 SHA-256、校验 JAR/原生包完整性并归档，再直接在本机（或远程 SSH）切换运行制品、重启服务并检查 systemd 状态。

1. 为共享 Bucket 开启[传输加速](https://www.alibabacloud.com/help/en/oss/user-guide/transfer-acceleration)。GitHub Actions 使用 `<bucket>.oss-accelerate.aliyuncs.com` 边缘端点直传产物。同机模式下的 Deplyt 与生产切换均优先使用 `OSS_PRODUCTION_ENDPOINT` 对应的[OSS 内网 Endpoint](https://help.aliyun.com/en/oss/user-guide/access-oss-via-bucket-domain-name) 读取、归档与回滚。
2. 授予 Deplyt 凭据对 `deplyt/photolib/*` 的 `oss:PutObject`、`oss:GetObject`、`oss:ListObjects`（条件限定 `oss:Prefix = deplyt/photolib/*`），并建议补充 `oss:DeleteObject` 以便在归档后自动清理 `deplyt/photolib/uploads/*` 暂存对象。确保 Bucket 生命周期规则对 `deplyt/photolib/` 归档前缀永久保留，且不会转到需要解冻的存储类型。
3. 对象键布局：
   - JAR（JVM）：`deplyt/photolib/photolib-backend-<run-id>-<部署记录ID>-<完整sha256>.jar`
   - 原生镜像（GraalVM Native Image）：`deplyt/photolib/photolib-native-<run-id>-<部署记录ID>-<完整sha256>.tar.gz`（包含 `photolib` Linux x86-64 ELF 可执行文件及伴随 `*.so` 动态库）
   - 临时上传中转对象：`deplyt/photolib/uploads/<run-id>-<随机ID>.{jar|tar.gz}`（校验并服务端 `CopyObject` 归档完成后自动清理）
   - 状态镜像：`deplyt/photolib/state/deployments/<部署记录ID>.json` 与 `deplyt/photolib/state/access.json`
   每次 CI 上传分配独立 ID，重跑也会保留自己的归档。对象按私有 ACL 写入。部署失败或回滚都保留已上传的归档对象。
4. **自动从 OSS 同步建立本地数据库**：
   - 每次部署记录或访问权限变更时，Deplyt 会自动将状态 JSON 镜像写入 OSS `deplyt/photolib/state/`。
   - 迁移到新服务器或状态目录为空时，Deplyt 启动时自动列举 OSS `deplyt/photolib/`：优先从 `state/deployments/*.json` 和 `state/access.json` 完整恢复历史记录与成员授权；对早期尚未写入 `state/` 的历史归档，自动解析制品对象键并结合 `db-snapshots/<部署ID>.sql.gz` 存在性重建本地部署记录（存在快照的恢复为 `succeeded` 并支持同步回滚数据库，其余恢复为 `archived` 并支持一键切换上线）。
   - 管理员也可随时在控制台「发布历史」页点击「从 OSS 同步」（`POST /api/deployments/sync`）手动触发增量同步。
4. 生产机需提供 `curl`、`bash`、`tar`、`sha256sum`、`flock`、现有的 `maint-on`、`maint-off` 和 `photolib.service`。若切换到原生镜像模式，生产机还需具备与构建环境兼容的 glibc、FreeType（`libfreetype6`）及系统字体。切换 JAR 时目录 `/opt/Photolib` 应仅有一个匹配 `photolib-backend-*.jar` 的运行包；切换到原生镜像时，脚本会将发布包解压到 `/opt/Photolib/native-releases/<运行ID>/`、更新 `/opt/Photolib/native-current` 符号链接，并通过 systemd drop-in（`/etc/systemd/system/photolib.service.d/zzz-deplyt-runtime.conf`，按字典序排在 `override.conf` 之后生效）覆盖 `ExecStart`；切回 JAR 时自动移除该 drop-in 恢复原有 JVM 启动参数。任意切换失败都会自动回滚回切换前的运行模式与数据库快照。
5. 控制台顶部会展示当前生效的部署模式（`JAR (JVM)` 或 `原生镜像 (Native)`），管理员可一键在 JAR 部署与原生部署之间切换，或在发布历史中选择任意已归档版本执行切换或回滚（`POST /api/deployments/{id}/switch`、`POST /api/deployments/{id}/rollback`）。记录保留原 SHA-256、制品格式、来源提交、运行编号和操作管理员。
6. **数据库快照与联动回滚**：每次停机切换前（处于 `maint-on` 维护期内），`restart.sh` 自动从生产目录 `.env` 解析 MySQL 连接信息并生成部署前逻辑快照。若新版本启动或状态检查失败，脚本在自动切回原运行模式的同时会自动恢复发版前数据库快照；切换确认成功后，若配置了 OSS 归档凭据，快照将通过预签名 PUT URL 上传至私有 OSS（`deplyt/photolib/db-snapshots/<部署ID>.sql.gz`）并立即删除本地临时文件，不在生产机磁盘残留（未配置 OSS 或上传偶发失败时降级保留在本地并自动轮转保留最新 10 份）。在控制台对曾上线成功的版本执行回滚或切换时，默认仅切换制品；管理员也可显式勾选「同时回滚数据库到此版本部署前的快照」并输入确认口令，脚本会在停服前先从 OSS 下载并校验目标版本快照（兼容本地遗留快照兜底），停服后将当前数据库备份上传至 `deplyt/photolib/db-snapshots/before-rollback-<部署ID>.sql.gz`，再将数据库与制品同步恢复到目标版本。

## 使用令牌部署 OSS 制品

| 配置 | 用途 |
| --- | --- |
| `OSS_ARTIFACT_URL` | HTTPS 对象下载 URL。私有 OSS 使用完整的 GetObject 预签名 URL，并保留签名参数。 |
| `OSS_ARTIFACT_NAME` | 可选，默认为 URL 中的文件名。下载端点的路径缺少文件名时，填实际的 `photolib-backend-*.jar` 文件名。 |
| `OSS_ARTIFACT_SHA256` | 可信构建产物的 SHA-256。更新对象时一并更新。 |
| `OSS_ACCESS_TOKEN` | 下载端点支持 Bearer 认证时填写。Deplyt 会发送 `Authorization: Bearer`。使用预签名 URL 时留空。 |

配置后，已授权成员可点「部署 OSS 制品」。Deplyt 会校验文件大小、SHA-256 和 JAR 必需条目。仅配置制品下载时，手动 OSS 部署和 CI 上传都通过 SSH 直接中转校验后的 JAR。配置归档凭据后可回滚到已成功部署并归档的版本。标准 OSS 的 STS SecurityToken 需与临时 AccessKey 配合签名，可以由凭证持有方提供预签名 URL。

## PhotoLib 账号授权与 GitHub

成员在 Deplyt 点「使用 PhotoLib 登录」，到 PhotoLib 批准配对，再回到 Deplyt 检查结果。首次验证后，账号会显示在管理员的「访问权限」页。管理员可在该页授予或撤销权限，成员刷新即可看到结果。回滚和仓库活动仍由 Deplyt 管理员操作。

如果使用原有的 PhotoLib 管理员单点登录，请在 PhotoLib 部署配套变更并配置相同的 `DEPLYT_PUBLIC_URL` 与 `DEPLYT_SSO_SECRET`。回调路径为 `/auth/callback`。未指定 `DEPLOY_ADMIN_PHOTOLIB_ID` 时，通过该单点登录验证的 PhotoLib 管理员可以管理 Deplyt。

为 `GITHUB_TOKEN` 授予 Contents、Pull requests、Actions、Dependabot alerts、Code scanning alerts、Secret scanning alerts 的 Read 权限。GitHub 仓库需启用对应扫描功能，控制台会在相应板块显示权限或功能错误。凭据扫描页只展示告警元数据。[GitHub PAT 权限文档](https://docs.github.com/en/rest/authentication/permissions-required-for-fine-grained-personal-access-tokens)

配置 `GITHUB_ACTIONS_TOKEN` 后，已授权成员可手动触发 PhotoLib `master` 上的 `build.yml`，并在 GitHub 查看运行进度。

配置 `GITHUB_TOKEN` 后，Deplyt 在后台同步默认分支的提交、全部 PR、工作流运行和三类安全告警。同步会读取 GitHub 提供的全部分页，也会同步提交详情、PR 统计和工作流作业。首次启动会立即同步，之后每 3 小时同步一次。管理员可以在 GitHub 数据页面点「手动同步全部」，页面会自动更新进度。手动同步启动后重新计算下次自动同步时间。

GitHub 数据保存在状态目录下的 `github/` 中，重启后可继续浏览。某一列表同步失败时保留该列表最近一次成功的数据。首次同步需要补齐历史详情，之后会复用未变动的详情，页面翻页从本地读取。

## 应急管理员登录

在中转机安装新版 Deplyt 后运行：

```sh
/opt/deplyt/deplyt generate-emergency-password
```

命令会输出随机密码和一行形如 `DEPLOY_EMERGENCY_PASSWORD_HASH='...'` 的配置。将密码保存到密码管理器，再把完整的配置行连同单引号写入中转机的 `/opt/deplyt/.env`，最后执行 `sudo systemctl restart deplyt`。应急密码只在 Deplyt 上配置。

配置后，登录页显示「使用应急密码登录」。此入口可在 PhotoLib 不可用时直接登录 Deplyt，授予 30 分钟的管理员会话，可查看部署记录、部署和回滚。操作记录使用「应急管理员」标识，登录事件也会写入 Deplyt 服务日志。更换或停用时，更新或清空哈希后重启 Deplyt。

## 连接 PhotoLib 的 GitHub Actions

在 PhotoLib 仓库配置以下 Actions 变量和 Secret，确保 `master` 上的 `build.yml` 包含中转部署任务。

| 类型 | 名称 | 值 |
| --- | --- | --- |
| Variable | `PHOTOLIB_DEPLOY_URL` | 中转机的 HTTPS 基地址，例如 `https://deploy.example.com`。 |
| Secret | `PHOTOLIB_DEPLOY_TOKEN` | 中转机 `.env` 中的 `DEPLOY_TOKEN`。 |
| Variable（可选） | `PHOTOLIB_DEPLOY_RUNNER` | 中转机仅在内网可达时，填能访问它的 Linux self-hosted runner 专用标签。留空时使用 `ubuntu-latest`。 |

在中转机的 HTTPS 反向代理中配置部署入口。使用内网 CA 时，将其根证书加入部署 runner 的信任库。以下 Nginx 片段放在 Deplyt 域名的 HTTPS `server` 块内。控制台与上传接口共用域名，默认 JAR 上限是 512 MiB，CI 和回滚最多等待一小时。

```nginx
location / {
    proxy_read_timeout 60m;
    proxy_pass http://127.0.0.1:8080;
}

location = /auth/callback {
    access_log off;
    proxy_pass http://127.0.0.1:8080;
}

location = /v1/deploy/photolib {
    client_max_body_size 512m;
    client_body_timeout 12m;
    proxy_http_version 1.1;
    proxy_request_buffering off;
    proxy_send_timeout 12m;
    proxy_read_timeout 60m;
    proxy_pass http://127.0.0.1:8080;
}
```

部署流程分为三步（同时向后兼容原有的二进制流直传）：
1. `POST /v1/deploy/photolib/upload-url`：携带 `Authorization: Bearer <token>` 与 JSON `{"name","format","runId"}`，向 Deplyt 申请阿里云 OSS 传输加速边缘端点的短期 PUT 预签名 URL 及暂存对象键（`deplyt/photolib/uploads/...`）。
2. GitHub Actions 直接 `PUT` 上传制品到返回的 OSS 边缘加速 URL。
3. `POST /v1/deploy/photolib`：携带 `Authorization: Bearer <token>` 与 `Content-Type: application/json`，请求体包含 `object`、`name`、`format`（`jar` 或 `native`）、`runId`、`commit` 及可选的 `activate`（默认 `true`）。Deplyt 从 OSS 拉取产物、自动计算真实 SHA-256 并校验 JAR / 原生发布包结构，通过 OSS `CopyObject` 归档为规范对象键并记录到本地数据库与 OSS 状态镜像；若 `activate=true`，直接在本机（或远程 SSH）执行切换重启并返回 JSON 结果。

单实例串行处理部署，正在处理时的新请求返回 `409`。通过校验的请求会继续执行，即使调用方断开。网络中断时可在 `journalctl -u deplyt` 中用 `run_id` 核实部署结果，再决定是否重跑工作流。

## 连接 PhotolibECI 的 GitHub Actions

1. 在 Deplyt 配置上述 OSS 归档凭据。在 `.env` 中将 `openssl rand -hex 32` 生成的独立令牌填入 `ECI_DEPLOY_TOKEN`，重启 Deplyt。
2. 在 HTTPS 反向代理中复制上方 `location = /v1/deploy/photolib` 配置块，副本的路径改为 `/v1/deploy/photolib-eci`，将请求体上限设为 64 MiB。
3. 在 `tobby888/PhotolibECI` 仓库设置 Actions 变量 `PHOTOLIB_DEPLOY_URL`（Deplyt 的 HTTPS 基地址）及 Secret `ECI_DEPLOY_TOKEN`（与中转机一致）。合并到 `main` 和直接推送均由 `push` 事件触发一次发布。PR 检查不使用上传令牌。

工作流通过 `POST /v1/deploy/photolib-eci` 发送 Linux amd64 运行包的原始字节。请求头包含 `Authorization: Bearer <ECI_DEPLOY_TOKEN>`、`X-Artifact-SHA256`、`X-Deploy-Run-ID` 和 `X-Deploy-Commit`（40 位提交 SHA）。Deplyt 校验整包摘要、Go 构建目标和运行库架构，通过一次私有 OSS PUT 更新固定对象 `deplyt/photolib/eci/photolib-eci-linux-amd64.tar.gz`，同时写入 `x-oss-meta-sha256`。成功返回 200 和含 `object`、`sha256` 的 JSON。并发上传返回 409。

运行包使用 `tar --format=ustar -czf`，压缩后最多 64 MiB，解压后含文件头和填充最多 128 MiB，单文件最多 64 MiB。包中只能有以下 9 个非空普通文件，权限为 `0644` 或 `0755`，均位于根目录，文件名无 `./` 前缀。打包时需用 `cp -L` 复制符号链接指向的实际文件。

- Go 工作进程 `photolib-eci`。
- 动态加载器 `ld-linux-x86-64.so.2`。
- Ubuntu 运行库 `libc.so.6`、`libm.so.6`、`libpthread.so.0`、`libdl.so.2`、`libresolv.so.2`、`libstdc++.so.6` 和 `libgcc_s.so.1`。

配置 `ECI_DEPLOY_TOKEN` 后，Deplyt 还会在归档 PhotoLib JAR 时，从 JAR 的 `BOOT-INF/classes/native/linux-x86_64/` 提取 `libphotolib-image.so` 和 `libvips-cpp.so.8.18.3`，将每个库发布为私有对象 `deplyt/photolib/eci/native/<该库的完整 SHA-256>/<文件名>`。边缘上传、直接上传、手动 OSS 部署复用已校验的暂存 JAR。历史切换和回滚时，后台任务重新读取目标 JAR 并核对归档摘要。旧 JAR 未包含这对库时跳过，原生包不参与。库发布独立在后台执行，失败仅写日志，不影响主站部署。若需要补发，恢复 OSS 权限后可重新部署同一 JAR。

Deplyt 现有的 `deplyt/photolib/*` 权限已覆盖上述对象。为 PhotoLib 的 ECI 凭据授予 `deplyt/photolib/eci/*` 的 `oss:GetObject`。新实例通过内网签名地址下载最新工作进程和与运行中 JAR 摘要匹配的库。单独上传工作进程不会重启主服务或切换 JAR、原生包。

## 本地验证

```sh
npm --prefix frontend ci
npm --prefix frontend run build
go test -race ./...
go vet ./...
bash -n restart.sh
```

测试中的 OSS、SSH、PhotoLib 和 GitHub 使用本地替身。
