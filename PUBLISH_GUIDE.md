# SpaceMap 发布流程

在仓库根目录操作。Docker Hub 仓库名为 `spacemap`。在 GitHub Actions 的仓库 Secrets 中配置 `DOCKERHUB_USERNAME` 和具备镜像读写权限的 `DOCKERHUB_TOKEN`。

## 版本准备

同步更新 `VERSION`、`internal/config/config.go` 的 `DefaultVersion` 和 `web/index.html` 的版本徽标、CSS 与 JS 查询参数。以 2.6.6 为例，在发布前运行以下检查。

```bash
GITHUB_REF=refs/tags/v2.6.6 ./scripts/check-version.sh
go test ./...
node --test tests/paths.test.cjs
```

上传前运行 `python3 packaging/spk/check-launcher.py dist/*.spk`，确认两种架构都注册了 DSM 应用类、包含窗口脚本及页面资源，并保留 7080 服务。实机覆盖安装并刷新 DSM 后，从主菜单和套件中心分别打开，检查窗口可缩放、可关闭，重复打开不会新建浏览器标签。

## 自动构建

| GitHub 事件 | Docker Image CI | Build & Publish Release |
|---|---|---|
| 向 main 或 master 提交 PR | 单元测试与双架构构建，不登录、不推送 | 不触发 |
| 推送 main 或 master | 测试通过后发布 dev 和 sha-短提交号 | 不触发 |
| 推送与 VERSION 一致的 vX.Y.Z 标签 | 测试通过后发布 latest、X.Y.Z 和 vX.Y.Z | 检查已有附件，按需构建和发布套件、二进制与校验清单 |

正式发布前确认标签指向已通过测试的提交。推送标签后，在 Actions 中分别核对两个工作流并检查 Release 的 11 个附件。镜像支持 linux/amd64 和 linux/arm64。开发分支推送不会覆盖正式版本标签。
