# 生产升级：官方 main 530c5e3 + fork patched.11-r6

生产目标是本机 Docker Compose `/opt/sub2api`，域名 `https://sub.aipcloud.xyz`。本次只重建应用容器 `sub2api`，没有重启 PostgreSQL 或 Redis。

- 部署时间：`2026-11-11T05:52:07.515685548Z`（UTC）。
- 旧镜像：`sub2api-fork:0.2.19-fork-patched.11-r5`。
- 新镜像：`sub2api-fork:0.2.21-fork-patched.11-r6`。
- 应用源码提交：`3be6c20305dbcfc2fdb3b10c8df06e65d44f49fa`。
- 官方合并点：`530c5e3a4f9c73ca2b0881191d0ef8e0d82c5484`（`upstream/main`，基于官方 0.2.21）。
- 镜像 ID：`sha256:e2588ac2a447021c62424951ebe53a637b8938891b04d8ef045401808ba0a52b`。
- 二进制 SHA256：`72e234ed11f9990beda1dcb72ccba914dd8b41bb4e6d58b08e060ca0773d36e7`。
- 镜像包含 `/usr/local/bin/pg_dump`、`/usr/local/bin/psql`，用于应用内数据库备份恢复。

## 合并与验证

保留本地语义 Claude Code 模拟、固定 TLS 指纹、代理建连重试、Anthropic 非额度/未知 429 的一次换号策略和换号审计等生产定制；合入官方 main 的迁移、请求体限制、OpenAI/Gemini/Antigravity/Grok 更新、缓存、邮箱黑名单和前端更新。合并时修正了官方新增清理依赖与本地 telemetry shutdown 的 wire 连接，并让测试桩覆盖 Anthropic 被动额度采样。

- `go test -p 2 -tags=unit ./internal/service` 通过。
- `go test -tags=unit ./internal/service -run 'TestAntigravityConnectionTest_VisibleOutput|TestGatewayForwardAnthropic429HTTPAndSSE' -count=1` 通过。
- handler、server/routes、managementmcp unit 包通过；组合并行执行曾出现一次非确定性 service 测试失败，随后隔离重跑 service 包通过。
- `go build -p 2 ./...` 通过。
- 前端国际化检查 3 项通过，Vue 类型检查与 Vite 生产构建通过。
- 独立 Postgres + Redis 副本恢复生产 dump 后启动新镜像，迁移完成，容器 `/health` 返回 `{"status":"ok"}`。
- 发布镜像 entrypoint 权限为 0755；修复 Dockerfile 的 `chmod +x` 在工作区 0600 源文件上生成 0711、导致 `su-exec` 后无法读取脚本的问题。

生产切换后，应用容器为 healthy、重启次数为 0；本机和公网 `https://sub.aipcloud.xyz/health` 均返回 `{"status":"ok"}`。PostgreSQL 容器 ID/启动时间保持为 `c3fdb966c5712eb65050c3a3bbb8a0124fbf55b6ae300af390bae05307bbfa1a1` / `2026-11-03T07:54:07.269018582Z`，Redis 保持为 `befd6bfcc30dff821e1b2a67cc068ef4a1a4eda4452523f0f8a5eb7f6cde3192` / `2026-10-16T22:27:12.191809914Z`。启动日志未发现 panic、fatal、迁移 checksum 错误或端口占用错误。

## 备份与回滚

- 备份目录：`/opt/sub2api/backups/pre-upstream-main-20261111T051716Z`。
- PostgreSQL custom dump：51,571,947 字节，SHA256 `21d8d9823f324d473e78aaa8243121c30004cff9927a0b4a141f9dec3e9754fe`。
- 回滚方式：恢复该目录中的 `docker-compose.override.yml`，再执行 `docker compose --env-file /opt/sub2api/.env -f /opt/sub2api/docker-compose.yml -f /opt/sub2api/docker-compose.override.yml up -d --no-deps sub2api`。数据库迁移不会自动回退，若需要数据回退需单独评估。

另一套 `sub2api-xiu-*` 容器在本次生产切换中未修改。
