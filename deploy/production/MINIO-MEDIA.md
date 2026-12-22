# 正式 Longdao 参考素材存储

正式实例的 MinIO 位于 `/www/longdao-minio`，使用主 Docker socket 的独立 Compose 项目 `longdao-media-storage`。宇彤实例不启用这项配置。数据目录为 `/www/longdao-minio/data`，容器替换不删除该目录。MinIO 的管理凭据与 Longdao 应用凭据分别保存在服务器的 `minio.env` 和 `app.env`，不得提交仓库。

- 私有桶 `longdao-media-references`，配额 20 GiB，所有对象按创建时间配置 7 天过期。实际删除由 MinIO 后台生命周期扫描执行；应用签发的 URL 不超过对象首次保存后的 7 天。
- Longdao 从内网通过 `http://172.19.0.1:18192` 上传，应用凭据只允许读取、写入和删除该桶的 `image-inputs/`、`video-inputs/`、`video-files/` 对象。
- 公网入口沿用 `https://images.longdaoec.com`。Caddy 只把上述前缀下的签名 GET/HEAD 转发给 MinIO，保留 Host、路径和签名查询参数，不记录这类请求的访问日志。用于下载的签名可被持有链接的人使用；避免将链接写入日志。
- `media_reference_storage.enabled` 默认关闭；正式蓝绿环境通过 `MEDIA_REFERENCE_STORAGE_*` 注入配置。异步图生图上传文件转成 HTTPS 签名链接；脑生云旧协议和 HappyWan 使用上传后的参考素材链接。调用方显式提供的外部 URL 沿用原行为。
- Redis 仍保存视频引用的归属和时效元数据，不保存素材字节。已有本地参考素材继续通过原目录和路由读到各自过期，不需迁移。生成成品继续使用既有下载流程。

发布后检查 MinIO 就绪接口、正式和宇彤的健康接口，以及测试对象的签名 GET、HEAD、Range、无签名拒绝和短期签名过期。无需调用付费模型。若切回旧应用镜像，旧磁盘素材仍可按原方式读取；已交给上游的 MinIO 签名链接依赖 MinIO 和 Caddy 继续运行。
