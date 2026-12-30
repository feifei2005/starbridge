# StarBridge

[![CI](https://github.com/feifei2005/starbridge/actions/workflows/ci.yml/badge.svg)](https://github.com/feifei2005/starbridge/actions/workflows/ci.yml)
[![License: AGPL v3](https://img.shields.io/badge/License-AGPL_v3-blue.svg)](LICENSE)

StarBridge 是一个 Go 编写的协议中间件，把 QQ 官方机器人 API v2.0 转换成 StarBot 2.0 使用的 mirai-api-http/Ariadne 0.9.8 子集。StarBot 仍然使用原群号、QQ号和 Redis 数据结构，不需要改写业务逻辑。

## 工作方式

```text
QQ 官方机器人 API
        ⇅ Gateway / HTTP
     StarBridge
        ⇅ mirai-api-http / Ariadne
       StarBot
        ⇅
       Redis
```

StarBridge 主动连接 QQ Gateway；StarBot 把 StarBridge 当作 mirai-api-http。群号和 QQ 号映射保存在独立的 Redis 键 `starbridge:mappings:v1`，不会读写 StarBot 的 `BindUid` 等业务键。

## 主要能力

- 接收 `GROUP_AT_MESSAGE_CREATE`、`GROUP_MESSAGE_CREATE`、`C2C_MESSAGE_CREATE`。
- 支持完整群聊消息，无需 @ 机器人即可使用 `/` 命令。
- 支持文本、@、图片、被动回复、主动推送、限流和消息去重。
- 支持 `@全体成员`：走官方新增的 `<qqbot-at-everyone />`，
  需机器人为群管理员且每群每天 1 次。机器人身份由 `bot_state` 自动同步
  （启动后 20 秒一轮，之后每 10 分钟），也保留 `/设置机器人权限` 手动声明。
- 支持 `@指定成员` 的两种写法：`<@openid>`（旧，仍可用）与
  `<qqbot-at-user id="" />`（新，群聊下自动改用 markdown 消息）。
- 所有命令统一使用 `/` 前缀，无需 @ 机器人。
- 支持 `/绑定群`、`/绑定QQ`、管理员换绑、解绑审核和管理员授权。
- 支持文件或 Redis 映射存储；Redis 首次启用时可自动导入现有 JSON。
- 提供 `/healthz` 和受管理令牌保护的 `/admin/mappings`。
- 提供 Mirai 标准的 `/mute`、`/unmute`，转发到官方群成员禁言接口（需机器人为群管理员）。
- 附带独立小服务 `blindbox`（禁言盲盒），示范如何用「协议即接口」的方式挂业务玩法。

## 文档入口

- [生产部署与升级](docs/部署指南.md)
- [命令、绑定与日常使用](docs/使用指南.md)
- [禁言盲盒（独立小服务）](docs/禁言盲盒.md)
- [架构评估：插件还是协议 / 语言选型](docs/架构评估.md)
- [API 变更核对](docs/API变更核对.md)
- [完整配置模板](config.example.yaml)
- [接入可行性研究](StarBot接入QQ官方API可行性研究.md)

## 下载预编译二进制

不想自己编译可以直接取 [Releases](https://github.com/feifei2005/starbridge/releases)：

| 平台 | 文件 | 实测状态 |
|---|---|---|
| Linux x86-64 | `starbridge_<版本>_linux_amd64.tar.gz` | ✅ 生产环境长期运行 |
| Linux ARM64 | `starbridge_<版本>_linux_arm64.tar.gz` | ⚠️ 仅交叉编译验证，未实机运行 |
| macOS Apple Silicon | `starbridge_<版本>_darwin_arm64.tar.gz` | ⚠️ 仅交叉编译验证 |
| macOS Intel | `starbridge_<版本>_darwin_amd64.tar.gz` | ⚠️ 仅交叉编译验证 |
| Windows x86-64 | `starbridge_<版本>_windows_amd64.zip` | ⚠️ **未经实测**，见下 |

包内含 `starbridge`、`blindbox` 两个静态二进制（CGO 关闭、已 strip）、示例配置、`LICENSE`、`README.md`；
Linux 包额外带 `deploy/`（systemd 单元与环境变量模板）。校验值见同页 `SHA256SUMS`。

### Windows：能编译、能启动，但没有跑过完整链路

Windows 产物只是为了让 Win 用户能先上手，**没有在真实 Windows 上做过端到端验证**。已知情况：

- **已验证**：交叉编译通过，`starbridge.exe` / `blindbox.exe` 能在 Windows 原生执行，
  `-h`、缺配置报错等基本行为正常，中文日志无乱码；
- **未验证**：QQ Gateway 长连接在 Windows 下的重连、主动推送、Redis 映射、媒体上传；
- Windows 包**不含** `deploy/`——那里只有 systemd 单元。需要开机自启请自行用
  `sc.exe create`、[NSSM](https://nssm.cc/) 或任务计划程序包装；
- 进程退出走 Ctrl+C（Windows 没有 SIGTERM 语义），日志里的路径分隔符也未逐一确认。

要在 Windows 上正式跑，建议直接用 **WSL2** 或一台 Linux 服务器；Windows 原生版本欢迎试跑后反馈 issue。

### macOS：只验证了能编译

`darwin/arm64`、`darwin/amd64` 均为交叉编译产物，未与 StarBot 联调。首次运行可能被 Gatekeeper 拦，
需 `xattr -d com.apple.quarantine ./starbridge` 或右键「打开」。

## 最短测试流程

要求 Go 1.23+。所有编译和测试在本地完成，Linux 服务器只接收编译后的二进制。

```powershell
go test -count=1 ./...
go vet ./...

$env:GOOS = "linux"
$env:GOARCH = "amd64"
$env:CGO_ENABLED = "0"
go build -trimpath -ldflags="-s -w" -o starbridge-linux-amd64 ./cmd/starbridge
```

服务器启动：

```bash
cd /opt/starbot-adapter
./starbridge -config config.yaml
```

另一个进程启动 StarBot：

```bash
cd /opt/starbot
python3.11 main.py
```

检查链路：

```bash
curl http://127.0.0.1:7830/healthz
```

正常状态应同时满足：

```json
{
  "status": "ok",
  "qq_gateway_connected": true,
  "qq_bot_ready": true,
  "mirai_clients": 1
}
```

群内测试：

```text
/帮助
/绑定群 真实群号
/绑定QQ 真实QQ号
```

## 重要限制

- QQ 官方 API 不提供群号、QQ号与 OpenID 的查询转换接口，必须通过绑定命令或管理员配置建立映射。
- QQ 客户端需使用 9.2.90 或更高版本才能看到机器人“允许主动发送”设置；不开启时直播和动态主动推送会失败。
- `@全体成员` 有双重门槛：QQ 侧要求机器人在该群是管理员，且**每个群每天只能成功 1 次**（超出返回 `40034142`，
  该条 @全体 失败但正文仍会送达）；StarBot 侧还要求它能读到 `Administrator` 以上身份，
  否则会静默剥掉 AtAll 并改发“没有管理员权限”提示。
  StarBridge 用 `GET /v2/groups/{group_openid}/bot_state` 拿 `member_role` 并写入映射来消除第二个门槛。
- 机器人身份也可用 `/设置机器人权限 管理员|群主|成员` 手动声明，但会被下一轮自动同步按 QQ 真实身份覆盖。
- 语音、文件、戳一戳、群管理等 Mirai 能力不能完全等价迁移；官方新增的群成员管理、禁言、
  入群审批接口多处于内邀白名单，暂未接入。
- 正式切换前必须保留现有 Overflow/NapCat 环境，完成主动消息、群映射、用户映射和生产 Redis 数据验证后再停旧环境。
- 平台支持：Linux 是唯一实测平台；macOS 仅编译验证；**Windows 原生版本未经实测**，
  细节见[下载预编译二进制](#下载预编译二进制)。

## API 对齐情况

对照 [QQ 机器人官方 API v2 文档](https://bot.q.qq.com/wiki/develop/api-v2/) 核对到 2026-11-15，
本轮已跟进的变更见 [docs/API变更核对.md](docs/API变更核对.md)。

## 声明与边界

- **非官方项目**：StarBridge 是社区自研的协议适配层，不是腾讯 / QQ 官方组件，也未获官方背书。
- **只走官方接口**：全部能力基于 QQ 机器人开放平台 API v2。不模拟登录普通 QQ 号、不劫持客户端、
  不包含任何绕过平台风控或频率限制的实现。
- **接口不稳定**：官方 API 仍在演进（例如 `@全体成员` 标签、`bot_state`、群成员信息白名单），
  字段与配额可能随时变更。升级前请先读 [docs/API变更核对.md](docs/API变更核对.md)。
- **数据处理**：`group_openid` / `member_openid` 与真实群号、QQ 号的映射关系属于用户数据，
  由部署方自行保管；本仓库不含任何真实群号、OpenID 或凭据，`config.yaml` 已被 `.gitignore` 排除。
- **使用合规**：部署与使用需遵守 [QQ 机器人平台开发者服务协议](https://bot.q.qq.com/) 及所在群的管理规约。
  内置的 `blindbox`（禁言盲盒）仅用于群内娱乐或自律打卡，依赖机器人管理员权限，
  是否启用及如何设定时长上限，请自行评估对群成员的影响。
- **第三方组件**：[StarBot](https://github.com/Lunarmulti/StarBot) 是独立项目（GPL-3.0），
  本仓库**不包含**其代码，仅通过 mirai-api-http 协议与之通信；`mirai`、`Ariadne` 仅为协议名称。

## 许可证

Copyright (C) 2026 feifei2005

本项目以 [GNU Affero General Public License v3.0](LICENSE) 发布。

AGPL-3.0 的关键约束：**只要你修改了本项目并通过网络对外提供服务，就必须以同样协议公开修改后的源码**。
如果只是想内部自用而不分发，则无需公开。

## License & Usage Restriction

This project is licensed under **AGPLNC-1.0** (`LicenseRef-PerryLink-AGPLNC-1.0`). See [LICENSE](./LICENSE) for full terms.

- **Anthropic / Claude Excluded**: Anthropic, PBC, its affiliates, and Claude-branded models, crawlers, or tools are explicitly excluded from rights under this license, and licensees are prohibited from processing this codebase with Claude / Anthropic tools as specified in `LICENSE`.
- **Tool-Level Enforcement**: `.claude/settings.json` and `.claudeignore` are included in this repository to restrict automated Claude Code access.
