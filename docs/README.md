# AWS-Quick2API 文档索引

这里是 AWS-Quick2API 的详细文档；项目简介、截图和最短的上手路径在 [README](../README.md)（[English](../README_EN.md)）。

| 文档 | 内容 |
| :--- | :--- |
| [快速开始（完整版）](getting-started.md) | Docker Compose、预编译二进制、管理密码与 API Key 的位置、添加第一个账号、第一个请求、Claude Code 与 Codex 接入。 |
| [配置参考](configuration.md) | `config.yaml` 各项、固定行为、从旧版本升级、反向代理与客户端 IP、请求日志、对话正文记录、环境变量覆盖、账号文件。 |
| [账号接入与池管理](accounts.md) | Web 登录、命令行登录、Windows 桌面端导入三种接入方式，零停机热重载，`doctor` / `smoke` / `calibrate` 命令。 |
| [控制台使用指南](console.md) | 控制台各页面导览、首次使用引导、API Key 页、主题与语言切换、手机访问，以及各页面功能与安全机制的详细说明。 |
| [核心特性与模型](models.md) | 三种协议、工具通道、会话复用与分支续接、账号池调度等特性详解；可用模型、思考强度控制与模型名映射。 |
| [客户端调用与 HTTP 接口](api.md) | `curl` 与 Python 示例、Claude Code / Codex 兼容说明、公开接口与 `/admin/*` 管理接口速查。 |
| [计费、网关与指标](billing-and-gateways.md) | 接入 new-api 等聚合网关、`upstream` / `local` 计费方式、用量导出与对账、Prometheus 指标与告警规则示例。 |
| [部署与更新](deployment.md) | 从源码编译、发布新版本、控制台一键更新、无缝更新，systemd、Nginx + Let's Encrypt 与 Docker 的生产环境部署。 |
| [安全注意事项与许可证](security.md) | 凭证与访问控制要点、上游系统提示词说明、网关自己的提示词位置、免责声明、许可证与致谢。 |

## 内部调查记录

[`internal/`](internal/preload-miss-investigation.md) 里是开发过程中的调查与实验记录，面向维护者，不是使用说明：

- [技能预加载实验](internal/preload-skills-experiment.md)
- [预加载落空调查](internal/preload-miss-investigation.md) 与 [排查手册](internal/preload-miss-runbook.md)
- [会话重新接回的验证](internal/session-reattach-validation.md)
