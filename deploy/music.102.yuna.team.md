# music.102.yuna.team 部署

应用使用同源拓扑：Caddy 直接提供 WebUI 静态文件，并将 `/api/*`、
`/stream/*`、`/ws/*` 反向代理到仅监听 `127.0.0.1:8080` 的 Yuzu 服务端。

网易云、QQ 音乐和 Bilibili 的本机 API 配置、启动及账号登录说明见
[sidecars/README.md](../../sidecars/README.md)。三个 API 仅监听回环地址，
主服务配置已启用；修改配置/重新构建后需重启 `yuzu-jukebox.service`。

安卓网页登录需在 `config.json` 设置：

```json
{
  "unified_auth": {
    "enabled": true,
    "verify_url": "http://127.0.0.1:5102/auth/unified/me",
    "login_url": "https://102.yuna.team/UnifiedAuth/",
    "public_url": "https://music.102.yuna.team",
    "cookie_name": "yuna_unified_auth"
  },
  "cors": {
    "enabled": true,
    "allowed_origins": [
      "https://localhost",
      "https://orahako.welain.com",
      "https://music.102.yuna.team"
    ],
    "allow_credentials": false
  }
}
```

`allowed_origins` 要把每个浏览器端消费者的 origin 逐条列出：`https://localhost`
对应 App 内置 WebView，`https://orahako.welain.com` 对应 Orahako Web 端插件
（插件以 `transport: "direct"` 直连服务端）。漏列的 origin 拿不到
`Access-Control-Allow-Origin`，浏览器会直接丢弃响应，插件侧表现为对应功能
静默缺失（例如管理页没有「外部账号登录（OIDC）」入口），而服务端日志里可能
什么都看不到——排查时先带 `Origin` 头请求一次确认响应头。

只替换对应配置块，保留其余 provider、数据库与密钥配置。更新服务端二进制并重启后，
`GET /api/v1/auth/unified/config` 应返回 `browser_login: true`；安卓端两种登录
都在浏览器完成，确认账号后点击返回 App。无需修改 102 网关，也无需为音乐服务
另配 OIDC 应用；网关自己的上游 SSO 若报错仍需由该身份服务解决。

仓库内准备完成后，用 root 权限安装服务：

```bash
sudo install -m 0644 \
  /home/yuna/yuzu-jukebox/yuzu-jukebox-server/deploy/systemd/yuzu-jukebox.service \
  /etc/systemd/system/yuzu-jukebox.service
sudo systemctl daemon-reload
sudo systemctl enable --now yuzu-jukebox.service
sudo systemctl status yuzu-jukebox.service --no-pager
```

`/etc/caddy/Caddyfile` 是 `/home/yuna/Caddy/Caddyfile` 的符号链接。首次安装
Caddy 站点前，先确认主配置中还没有同名站点，再备份并追加配置；同时更新
`yuna102server` 中保存的部署副本：

```bash
grep -n 'music\.102\.yuna\.team' /home/yuna/Caddy/Caddyfile || true
cp -a /home/yuna/Caddy/Caddyfile /home/yuna/Caddy/Caddyfile.before-yuzu-music
cat /home/yuna/yuzu-jukebox/yuzu-jukebox-server/deploy/caddy/music.102.yuna.team.caddy >> /home/yuna/Caddy/Caddyfile
cp -a /home/yuna/Caddy/Caddyfile /home/yuna/yuna102server/deploy/Caddyfile
sudo caddy validate --config /etc/caddy/Caddyfile
sudo systemctl reload caddy
```

验证：

```bash
curl -I https://music.102.yuna.team/
curl -sS -X POST https://music.102.yuna.team/api/v1/auth/guest \
  -H 'Content-Type: application/json' \
  -d '{"name":"deploy-check"}'
```

若 Caddy 校验失败，在 reload 前恢复：

```bash
cp -a /home/yuna/Caddy/Caddyfile.before-yuzu-music /home/yuna/Caddy/Caddyfile
cp -a /home/yuna/Caddy/Caddyfile /home/yuna/yuna102server/deploy/Caddyfile
```
