# 安全注意事项与许可证

凭证与访问控制要点、上游系统提示词说明、网关自己的提示词位置、免责声明、许可证与致谢。　[← 返回 README](../README.md) · [文档索引](README.md)

## 注意事项与许可证

- **凭证安全**：`config.yaml`、数据目录（`data/`，含账号令牌与自动生成的 API Key）、`quick2api.env` 均包含敏感密钥或账号令牌，请务必保持 `0600`（目录 `0700`）权限，切勿提交到公开代码仓库。
- **`/v1` 的访问控制**：
  - **鉴权失败限流**：推理 Key 缺失、错误或已吊销的请求按客户端 IP 计数，同一地址 5 分钟内失败 20 次后，该地址收到 `429` 并带 `Retry-After`，持续 5 分钟；锁定期间该地址的请求在校验 Key 之前就被拒绝，带正确的 Key 也一样。成功的请求不受影响。客户端地址的取法见[「反向代理与客户端 IP」](configuration.md#反向代理与客户端-ip)：反代没有加入 `trusted_proxies` 时，所有客户端会被当成同一个地址，一个出错的客户端就可能锁住所有人。
  - **占位符 Key**：`api_keys` / `admin_api_keys` 里看起来像占位符的值（含 `replace`、`change-me` / `changeme`、`your-key` / `your_key` / `your-api-key`、`<…>`，或全是 `x` / `*`）会让启动直接报错，控制台保存配置时同样拒绝；短于 16 个字符的 Key 只在启动日志里给出弱 Key 警告。默认的 `api_keys: []` 会在首次启动生成随机 Key。
  - **`/healthz` 的输出量**：匿名的远程调用者只得到 `{"status","service"}`；版本、可用账号数、活跃会话与上游状态只给本机回环直连的调用者、控制台会话和管理 Key，见[「HTTP 接口速查」](api.md#http-接口速查)。
- **上游系统提示词说明**：Amazon Quick 服务端会在每次会话中由云端自动注入其内置系统指令与环境定义，因此上游返回的 `prompt_tokens` 基准会高于用户实际发送的消息长度，这是 Amazon Quick 服务端的固有行为，通常会被上游提示词缓存命中（可在控制台或响应 `cached_tokens` 中观察到较高缓存命中率）。
- **网关自己加的提示词都在一个文件里**：`internal/prompts/prompts.go`。每轮都附加的有“客户端展示说明”（约 270 token）和“身份说明”（约 320 token），带工具时再加“工具路由说明”；`tool_choice`、`response_format`、分段发送、占位符和附件说明等只在对应情况下出现。想看或想改措辞，只改这个文件；一个测试会在别处再出现同样的文字时失败。
- **免责声明**：见 [README 的合规声明](../README.md)。本项目仅供个人学习、协议研究与自用接口适配，请遵守相关服务条款与当地法律法规。

### 许可证与致谢

基于 [MIT License](../LICENSE) 开源。

- 本项目基于 [anon0v0/quick2api](https://github.com/anon0v0/quick2api)（MIT）二次开发，保留其原始版权声明。
- 云端会话传输（每会话独立连接 + 虚拟设备工具注册与路由、历史导入、会话复用）的设计与部分实现移植自 [hnewcity/QuickWay](https://github.com/hnewcity/QuickWay)（MIT），其许可证全文见 [NOTICE](../NOTICE)。
- Responses 命名空间 / 自由格式工具的扁平化命名与 Claude Code 请求兼容处理参考 QuickWay 的 `src/openai.rs` 与 `src/compat.rs`（MIT）。
