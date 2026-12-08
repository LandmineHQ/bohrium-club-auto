# 服务器端远程登录

玻尔生态全站（`club.bohrium.com`、`www.bohrium.com`、`platform.bohrium.com`）共享 `.bohrium.com` 域下的 JWT Cookie `brmToken`。本程序支持五类远程登录方式，**无需在本地电脑长期运行**。

## 方式一：微信官方扫码（推荐）

1. 在管理面板点击 **「添加 / 登录账号」** → **「微信扫码」**；
2. 点击 **「获取 / 刷新二维码」**，服务端向 `platform.bohrium.com/api/account/wechat/login_qrcode` 申请官方二维码；
3. 手机微信扫码并确认，页面串行轮询 `/api/bohrium/wechat/poll`。如果玻尔返回 `binding`，弹窗会切换到 **绑定手机号**：填写国家/地区代码和手机号，点击获取验证码并手动完成腾讯图形验证，输入 6 位短信验证码，再点击 **绑定并登录**；
4. 绑定请求使用该二维码轮询返回的微信身份，调用官方 `PUT /api/account/wechat/regist_and_bind`，取得登录凭据后自动：
   - 解析 JWT 内的 `userId`、`orgId` 与过期时间；
   - 查询 `/bohrapi/v1/account/info` 获取账号信息；
   - 检查 `club.bohrium.com/api/platform/session`，若尚未绑定社区则自动调用 `POST /api/enroll` 完成绑定；
   - 保存账号（新账号默认不进入 OpenAI 路由池）。

微信绑定身份只在服务端内存暂存，前端只持有 10 分钟有效的临时引用；过期、服务重启或重新开始登录时，请重新获取二维码。验证码错误可重新输入后提交；手机号已注册或已绑定其他微信时，按提示使用原账号登录或在官网处理绑定，程序不会自动合并账号。轮询和绑定失败会在页面显示，关闭弹窗会取消旧轮询并清空旧二维码。

### 一次扫码只对应一套设备

申请二维码时服务端先抽取一套设备标识（`User-Agent`、屏幕宽高、内存），并以玻尔返回的 `sceneId` 为键暂存 15 分钟。此后同一 `sceneId` 的每一次轮询、发送短信以及提交手机号绑定都复用这套值，因此一次扫码从始到终只呈现一台设备，不会在轮询间隙或绑定环节换成另一套分辨率或 UA。登录成功后该场景立即失效，重放到同一个 `sceneId` 也不会复用旧设备。

场景缓存的生命周期必顶比绑定引用的 10 分钟更长：绑定引用在扫码返回 `binding` 时创建，而短信与绑定提交发生在其后，若两者同时过期，绑定环节就只能回退到默认设备。超出 15 分钟或服务重启后重新获取二维码即可，最多同时暂存 128 个待完成场景，超出时返回 HTTP `429` 并提示稍后重试。未命中场景（例如手工拼接 `sceneId` 轮询）不会报错，而是回退到默认设备完成登录。

此流程无需新增配置，使用现有管理员鉴权、Chrome 请求指纹与出站代理。

::: tip 扫码与绑定验证
官方二维码申请与扫码轮询不触发腾讯图形验证码；若需要绑定手机号，获取短信验证码时会要求您手动完成腾讯图形验证。验证码组件加载失败或超时后，可以再次点击「获取验证码」重新加载；加载失败期间不会发送短信。
:::

## 方式二：Google / Apple / CARSI / 飞书 / 北大 IAAA（OAuth 第三方登录）

1. 切换到 **「Google / 第三方」** 标签页，选择对应登录方式（支持 `Google`、`Apple`、`CARSI 高校`、`飞书 Feishu`、`北大 IAAA`）；
2. 服务端调用 `platform.bohrium.com/api/account/oauth_url` 获取最新官方授权链接并在新标签页打开；
3. 在授权页完成登录后，浏览器会跳转到 `login.bohrium.com` 或 `platform.bohrium.com/auth-code`（地址栏含 `code=` 或 `token=`），复制该完整回调网址粘贴回控制台输入框，点击 **「完成 OAuth 验证登录」**，服务端通过 `POST /api/oauth/verify` 完成换票并持久化会话。

## 方式三：手机 / 邮箱验证码登录

在 **「验证码」** 标签页选择手机号或邮箱（支持勾选 **海外通道 `en-us`**），点击 **「获取验证码」** 后，后端会调用 `/api/bohrium/captcha/prepare` 获取初始化参数，并在当前浏览器中弹出官方腾讯云人机图形验证（`TJCaptcha.js`）；您手动完成滑块/点选验证后，前端自动将验证票据（`ticket`、`randStr`、`captchaAppId`）随发送请求提交至 `send_by_phone_v3` / `send_by_email_v3`，输入收到的验证码即可登录。

## 方式四：账号密码登录（支持学术码）

支持手机号、邮箱或学术码（Account ID）+ 密码登录，复现了 `platform.bohrium.com` 的 AES-128-CBC（PKCS7 + 双重 Base64）加密逻辑；提交前先通过 `/api/captcha/check_user` 判断是否免验，如需人机验证则自动在页面弹出官方腾讯云图形验证组件供您手动完成验证，再携带验证票据提交 `/api/account/v3/login`。

::: warning 上游阿里云 WAF 说明
`platform.bohrium.com` 对部分后端直连发码/密码登录请求可能返回阿里云 WAF 浏览器环境质询（本程序不会绕过 WAF）。若遇到拦截提示，请直接点击弹窗内的 **「打开官方登录页」** 链接（点击后自动切到「导入 Token」页签）在新标签页完成官网登录，再将 Cookie 中的 `brmToken` 粘贴到 **「导入 Token」** 页签（导入一次后后台自动续期），或使用 **微信扫码 / 第三方 OAuth**。
:::

## 方式五：导入 `brmToken`

点击 **「打开玻尔官方登录页」** 链接（可直接复制该链接分享给自己）在新标签页完成登录，链接会携带桌面通道所需的 `business` / `channel` / `client_capabilities` 参数；完成后回到本页在 **「导入 Token」** 标签页提交，或从已登录 `club.bohrium.com` / `www.bohrium.com` 的浏览器 DevTools → Application → Cookies 中复制 `brmToken`（支持直接粘贴整段 Cookie 字符串）后提交即可。

## 自动续期机制

开启设置中的 **「后台自动续期 brmToken」**（默认开启）后，调度器每 30 分钟检查一次 JWT 有效期：当距离过期不足 48 小时或距上次续期超过 24 小时时，自动调用 `POST /platform-gateway/v1/account/refresh_token` 刷新并持久化新 Token。
