# HappyWan 上游接入

在 Longdao 上游账号中选择 OpenAI 类型、API Key 账号和「阿里云百炼 HappyWan」视频协议。填写百炼业务空间专属 HTTPS 域名（不带 API 路径）、同地域的 API Key、实际已开通的模型映射，并配置各分辨率的每秒模型价格。账号应启用视频能力并加入调用 Key 所属的分组。若启用了上游域名白名单，需加入业务空间域名。

SEP 继续使用现有创建、查询、取消、下载和查账接口。参考视频生视频使用 `X-Video-Operation: video-to-video`。先经 `POST /v1/videos/references` 上传 MP4/MOV（单个最多 90 MiB），然后在 `POST /v1/videos` 的 JSON 中引用文件。需要报价时，按同一 `model`、`operation`、时长和分辨率取得报价并随创建请求传递原有报价头。

```json
{
  "model": "happywan",
  "seconds": 2,
  "resolution": "480p",
  "generate_audio": false,
  "metadata": {
    "content": [
      { "type": "text", "text": "参考视频1的镜头移动，生成一段新画面。" },
      { "type": "video_url", "role": "reference_video", "video_url": { "reference_id": "<上传返回的编号>" } }
    ]
  }
}
```

也可使用 `video_url.url` 提供公网 HTTPS 地址。最多 10 段参考视频，可与最多 9 张参考图组合；素材顺序保留。上传的参考视频继续使用 Longdao 签名地址，归属由原 Key 和分组校验。参考视频的时长、帧率与分辨率由百炼校验，平台保留返回的具体错误。

客户报价按指定的输出秒数，最终客户费用按冻结的每秒价格和百炼实际输出时长计算，输入视频时长不算入该客户计价规则。供应商计费与客户费用分别核对。上游没有给出可信用量时，费用保持待核对。创建断线且没有任务 ID 时不自动补发，不向客户收费。

本地任务关联保留 7 天；百炼任务查询及视频源链接有效期为 24 小时，需及时下载成品。HappyWan 仅能取消百炼处于排队状态的任务。
