# 宇彤 Longdao 部署

目标：`121.37.128.126` 上的 `/www/longdao-yutong`，域名 `yutong.longdaoec.com`。使用默认 Docker socket 和独立的 `longdao-yutong` Compose 项目。正式 Longdao 的更新脚本继续管理原实例；本实例单独升级。数据和备份不得与正式实例混用。

## 准备

- 使用已核对的 Longdao `2026.12.16-1` AMD64 镜像。三个镜像使用 `longdao-yutong/*` 本地标签，来自服务器已有的镜像。Compose 不会自动拉取。
- 在目标目录运行 `bash prepare.sh`。脚本创建新数据目录，独立生成数据库、Redis、管理员、JWT、TOTP、余额通知和视频素材签名密钥，并校验 Compose。`.env` 和 `video-legacy.yml` 仅保存在目标服务器。这一步不导入镜像、不启动容器。
- 检查端口 `172.19.0.1:18190` 可用，且 `172.30.90.0/24` 和 `172.30.91.0/24` 未被占用。PostgreSQL 和 Redis 不发布宿主机端口。应用使用默认 Docker 管理的出网网络。
- 三个容器合计最多使用相当于 4 个 CPU 核心和 5 GiB 内存。同机仍共用磁盘和外网，首启和验收期间检查宿主机负载以及正式服务健康，若出现退化，先暂停宇彤实例的操作。无需重启或修改任一 Docker daemon。

## 启动和接入

1. 在低负载窗口进入目标目录，复查端口、网段、可用磁盘和正式服务健康，运行 `bash prepare.sh --stage-images` 导入固定镜像。检查正式服务仍健康，再运行 `docker -H unix:///var/run/docker.sock compose --env-file .env up -d --wait --wait-timeout 240`。确认数据库是新建库、迁移完成，并检查 `http://172.19.0.1:18190/health`。用 `docker compose exec -T app` 检查容器访问脑生云 HTTPS；无凭据的模型列表返回 401 即可证明连接正常。启动失败或正式服务出现异常时，只停止宇彤项目的容器：在本目录运行 `docker -H unix:///var/run/docker.sock compose --env-file .env stop`。
2. 首次启动会生成 `app-data/config.yaml`。确认其中还没有 `video_legacy:` 后，先备份这个文件，再把 `video-legacy.yml` 的内容并入，保留文件所有者和 0600 权限。重启宇彤 `app`，再次检查健康状态。`/media/video-inputs/` 和签名链接使用宇彤域名、独立密钥及存储目录。
3. 先从现有 Caddy 容器验证新端口可达。只有宇彤实例健康、数据库迁移和出网验证都通过、且正式服务健康时，才准备开放域名。备份现有 Caddyfile，把 `Caddyfile.site` 新增到正式 Longdao 蓝绿标记块之外；检查完整候选配置只多一个站点，校验后热加载，不重启 Caddy。复查宇彤和正式域名的 HTTPS 健康检查，以及宇彤 SEP 的访问。若正式服务异常，立即恢复备份配置并热加载。回退保留宇彤的数据。
4. 配置宇彤独立的上游凭据、对话/图片/视频分组、模型报价和额度。登记 `sep-yuutong` 的签名、加密公钥及余额回调 `https://ai.yuutong.com/api/compute-integration/balance-events`。余额通知使用新实例的验签公钥和 `yutong-events-v1`。在正式切换前核对现有宇彤 SEP 是否有旧实例未完任务或账单。
5. 用新实例签发的模型目录 Key 验证 `GET /v1/models`，然后联调签名、企业开户、对话、图片、视频、人民币账单和余额通知。验收后才替换宇彤 SEP 后端镜像、凭据和验签公钥；现有宇彤 SEP 用户访问域名不变。

## SEP 素材存储切换

宇彤 Compose 默认开启 `GATEWAY_MEDIA_REFERENCE_URLS_ONLY`，并关闭图片结果的 S3 存储。部署包含该开关的算力镜像前，先让 SEP 改用签名 HTTPS 地址。需要分批切换时，可在宇彤 `.env` 暂设 `GATEWAY_MEDIA_REFERENCE_URLS_ONLY=false`。

异步改图提交 `images[].image_url`。Seedance 和 HappyWan 图生视频、视频生视频通过 `POST /v1/videos` 的 `metadata.content` 提交 `image_url.url` 或 `video_url.url`，沿用原报价和任务接口。宇彤开启该开关后，`POST /v1/videos/references` 返回 410，生成接口的 multipart 请求返回 415。旧 `vref_` 仍可读取。等旧素材和在途任务全部结束，再移除 `video-inputs` 挂载。
