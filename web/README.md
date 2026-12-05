# quick2api 控制台前端

React 19 + TypeScript + Vite。构建产物直接写进 `../internal/webui/assets/`，由 Go 的 `go:embed` 打进二进制，部署时不需要 Node。

```
web/
├── src/
│   ├── api.ts, store.tsx        请求封装、登录态/主题/提示/轮询（usePoll）
│   ├── components/              Layout、Modal/Drawer、PoolBar、HourlyChart、RequestsTable…
│   ├── pages/                   概览、账号池、用量统计、运行日志、调试、设置、请求详情抽屉
│   └── styles/                  tokens（亮/暗主题）→ base → components → shell → pages
└── mock/server.mjs              开发用的假 /admin API（338 个账号，状态分布仿照线上）
```

## 开发

```bash
cd web
npm ci

# 方式 A：接真实网关（默认 http://127.0.0.1:18082，用 QUICK2API_BACKEND 改）
QUICK2API_BACKEND=http://127.0.0.1:18082 npm run dev

# 方式 B：不依赖网关，用 mock（密码 mock）
npm run dev:mock                                   # 终端 1，监听 18090
QUICK2API_BACKEND=http://127.0.0.1:18090 npm run dev   # 终端 2
```

打开 `http://localhost:5173/`。路由用 hash（`#/accounts?state=monthly_quota`），后端不需要为前端路由做任何配置。

## 构建并提交产物

```bash
cd web
npm run build        # tsc --noEmit + vite build，写入 ../internal/webui/assets/
```

`internal/webui/assets/` 里的 `index.html`、`app.js`、`style.css` 是提交进仓库的构建产物（CI 只跑 Go，所以发布时嵌入的就是它们）。**改了 `web/` 之后必须重新构建并一起提交**；CI 的 `web` 任务会重新构建并在产物与提交不一致时失败。

## 约定

- 颜色、圆角、字体只用 `styles/tokens.css` 里的变量，不在组件里写死色值；新增状态色要同时给亮、暗两套。
- 每个状态除颜色外都带文字标签；可点击的目标不小于 24px。
- 页面数据用 `usePoll`（自动随 5 秒时钟刷新，保留上一份数据）；账号列表的筛选、排序、分页都在 URL 里。
- 请求正文等不可信文本只通过 React 文本节点渲染，不使用 `dangerouslySetInnerHTML`。
- CSP 是 `default-src 'self'`（样式允许内联）：不要引入外部字体、脚本或 CDN。
