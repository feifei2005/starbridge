# StarBot 接入 QQ 官方 API v2.0 可行性研究

> 研究对象：StarBot 2.0（Python 分支，`Starlwr/StarBot` 仓库 `python` 分支，v2.0.18）
> 对照：QQ 机器人官方 API v2.0（`bot.q.qq.com`）
> 研究日期：2026-08-04

---

## 实施更新（2026-08-05）

本研究中“不可行”指**无法完整、透明地复现 Mirai 的全部语义**，尤其是 `@全体`、真实群号/QQ号和混合消息链。当前仓库已经按“只兼容 StarBot 2.0 实际使用的 Ariadne 调用子集”实现 StarBridge，因此技术结论修正如下：

- **完整替代 Mirai：仍不可行。** QQ 官方 API 不提供的能力无法由中间件补出。
- **让 StarBot 2.0 的推送、查询命令和 B站 UID 绑定在明确降级下运行：可行，且已有实现。**
- 群号、用户 QQ 号必须显式映射到官方 OpenID；未配置身份只使用持久化本地别名。
- `union_openid` 用于让同一用户在群聊和私聊中共享 StarBot/Redis 身份；已有 Redis 绑定通过旧 QQ 号形式的 `legacy_id` 继续复用。
- `AtAll` 降级为文本，文本和图片可能拆成多条官方消息。

实现范围、配置方式和剩余限制以 [README.md](README.md) 为准。以下正文保留为完整能力差距和选型风险记录。

---

## 一、结论速览

**"扔掉 Mirai，通过中间层把 StarBot 接到 QQ 官方 API v2.0"——这条路在 StarBot 2.0 上不可行，原因有两层：**

1. **技术层**：StarBot 2.0 与 Ariadne（mirai-api-http 协议封装）深度耦合，没有现成的"官方 API → mirai-api-http 协议"桥接层；自己写这个桥接层比直接重写还难。改造影响面覆盖 `starbot/core` 大半模块 + 整个 `commands/` 目录。
2. **能力层（更致命）**：即使重写，官方 API 在群聊场景下**不支持 @全体成员**、**用 group_openid 而非群号**、**图片需先上传拿 file_info**——这三点直接阉割 StarBot 的"开播@全体""按群号配置推送""绘图式动态直发"等核心体验。

**同时，官方 API 的主动消息配额在 2026-06-22 后已全量重新开放（1000 条/天/群），B 站推送的"量"不是问题，问题在"能力形态"。**

**推荐路径**：若坚决弃用 Mirai，走 `nonebot2 + nonebot-adapter-qq`（官方 API 适配器）从零重写 B 站推送，复用 StarBot 的 B 站数据抓取思路，但接受功能阉割（无 @全体、群配置改 openid）。详见第七、八节。

---

## 二、两个链接的真实关系

| 维度 | StarBot 项目（文档1） | QQ 官方 API v2.0（文档2） |
|---|---|---|
| 本质 | B 站直播/动态推送 bot | 腾讯官方机器人开放平台 |
| 接入方式 | Mirai 逆向模拟 QQ 客户端，登录普通 QQ 号 | AppID/AppSecret 官方鉴权 |
| 依赖组件 | Java + Mirai + qsign 签名服务 + Redis + Python | 官方 SDK（botpy/botgo/bot-node-sdk） |
| 风控 | 高（需签名服务绕风控，易冻结） | 无（官方授权） |
| 是否互通 | ❌ StarBot 代码硬绑 Ariadne，不调用官方 API | ❌ 官方 API 不认 Mirai 登录的普通号 |

二者是**互不兼容的两条技术路线**，不是一个生态。

---

## 三、QQ 官方 API v2.0 能力核实（2026-06-22 最新）

> 来源：官方"消息收发概述"页 + "发送消息"页。曾出现过"每月 4 条/群"的旧规则（2025-04 主动推送被短暂关闭），**已被 2026-06-22 更新取代**。

### 主动消息配额（群聊，2026-06-22 后）

| 认证类型 | Bot 维度频控 | 单群频控 | 每日上限 |
|---|---|---|---|
| 企业认证 | 60/qpm | 20/qpm | 1000 条/群 |
| 个人认证 | 60/qpm | 20/qpm | 1000 条/群 |
| 未认证 | 30/qpm | 20/qpm | 1000 条/群 |

- **1000 条/天/群对 B 站推送完全够用**（一个群一天几十条顶天）。
- **前置条件**：群主必须在 QQ 客户端打开「机器人主动在群聊内发言」开关。
- 用户可单方面在客户端关闭"接收主动消息"，关闭后主动消息一律失败。

### 被动消息时效

| 场景 | 有效期 | 每条消息可回复次数 |
|---|---|---|
| 单聊 | 60 分钟 | 4 次 |
| 群聊 | 5 分钟 | 5 次 |
| 频道 | 5 分钟 | - |

### 接入票据

- `AppID` + `AppSecret`（旧的 Token 鉴权已废弃，用 Access Token）。
- 接口域名：正式 `https://api.sgroup.qq.com/`，沙箱 `https://sandbox.api.sgroup.qq.com/`。
- 新增机器人默认启用 **IP 白名单**，需在管理端填写部署 IP 才能连 WebSocket / 调 OpenAPI。
- WebSocket 与 Webhook 两种连接方式。

---

## 四、StarBot 2.0 源码耦合分析

### 4.1 项目状态（关键前提）

README 原文：
> 由于 Python 的性能原因，从 2025 年 6 月 9 日起，本 Python 分支将不再进行除 bug 修复外的其他更新。已基于 Java 对本项目进行 3.0 版本的重构，将于 2025 年 6 月开始测试，并将于 3.0 正式版本发布后完全停止维护本分支。

**在停维分支上做大改造不划算。** 最近一次提交是 2025-12-27（仅 bug 修复）。

### 4.2 `starbot/core` 模块结构

| 文件 | 大小 | 职责 | 与 Ariadne 耦合度 |
|---|---|---|---|
| `bot.py` | 15KB | 入口、启动 | **极高** |
| `datasource.py` | 16KB | 推送配置数据源 | 低 |
| `dynamic.py` | 3KB | 动态爬虫 | 低 |
| `live.py` | 38KB | 直播推送核心逻辑 | **高**（构建消息） |
| `model.py` | 15KB | 数据模型 | 中 |
| `room.py` | 30KB | 直播间弹幕连接 | 低（连 B 站 WS） |
| `sender.py` | 18KB | **消息发送器** | **极高** |
| `server.py` | 4KB | HTTP API | 中 |
| `user.py` | 14KB | B 站用户操作 | 低 |

### 4.3 `bot.py` 关键耦合点（源码实证）

```python
from graia.ariadne import Ariadne
from graia.broadcast import Broadcast
from graia.saya import Saya
```

- `Ariadne.options["StarBotDataSource"] = datasource` —— 全局状态塞进 Ariadne
- `Ariadne.options["default_account"] = self.__datasource.bots[0].qq`
- 命令加载：`saya.require("starbot.commands.builtin")` —— **整个 `commands/` 目录按 Ariadne 的 `ListenerSchema` 写**，监听 `GroupMessage`/`FriendMessage` 等 Ariadne 事件
- 启动：`Ariadne.launch_blocking()` —— 事件循环就是 Ariadne 的 `Broadcast.loop`
- `bcc = create(Broadcast); loop = bcc.loop` —— 连事件循环都依赖 Ariadne

**结论**：Ariadne 不是 StarBot 的一个可插拔后端，而是它的**运行时基座**。换掉 Ariadne = 推倒事件循环、命令系统、消息发送三层。

---

## 五、能力差距：官方 API 做不到的事

即使投入大重写把消息层换成官方 API，以下 StarBot 核心体验**无法完整复现**：

| StarBot 功能 | Ariadne（Mirai）实现 | 官方 API v2.0 | 差距 |
|---|---|---|---|
| **开播 @全体成员** | `AtAll` 组件 | ❌ 不支持 @全体，只能 @特定 `user_openid` | **核心卖点丢失** |
| **按 QQ 群号配置推送** | 配置里直接写群号 | 用 `group_openid`，且无法从群号反推，需群先添加 bot 后从事件获取 | 配置体系要重做 |
| **绘图式动态直发图片** | `MessageChain.create(Image(path=...))` | 先上传文件拿 `file_info`（有 TTL），再发 `msg_type=7`；单聊/群聊上传接口不互通 | 流程复杂化，需管理 file_info 过期 |
| **群内实时查询命令** | 监听 `GroupMessage`，无时效限制 | 被动消息 5 分钟有效期，需带 `msg_id` | 命令需在 5 分钟内响应 |
| **临时会话回复** | 自由发送 | 受主动/被动配额约束 | 体验降级 |
| **@指定群成员订阅** | `At(target=qq)` | `@user_openid`，需先有 openid | 需维护 openid 映射 |

> 注：官方 API 是否完全不支持 @全体，建议在沙箱实测确认；但从发送群消息接口字段（`content`/`markdown`/`media`/`keyboard`）看，无 AtAll 能力。

---

## 六、"中间层"方案为何不可行

用户设想：写一个中间层，把官方 API 包装成 Ariadne/Mirai 能对接的协议，让 StarBot 以为还在连 Mirai。

**三个死结：**

1. **协议差异太大，无现成桥接层**：
   - 社区有 `nonebot-adapter-qq`（官方 API → NoneBot 事件）和 `onebots/adapter-qq`（官方 API → OneBot v11，Node.js）。
   - 但 Ariadne 用的是 **mirai-api-http v2 协议**，不是 OneBot，也不是 NoneBot 事件。**没有任何项目做"官方 API → mirai-api-http 协议"的反向桥接**，因为协议语义差异大（事件模型、消息结构完全不同），投入产出比极低。

2. **自己写桥接层比直接重写还难**：
   - 要把官方 API 的异构事件（`GROUP_AT_MESSAGE_CREATE` 等）硬塞进 mirai-api-http 的事件格式，再把 mirai-api-http 的发消息指令翻译回官方 API 的 `POST /v2/groups/{group_openid}/messages`。
   - 其中 @全体、群号映射、图片上传这些差异点在协议层根本无法透明转换。

3. **StarBot 停维**：在停维分支上做这种大改造，后续无法跟随上游更新。

---

## 七、可行方案对比

| 方案 | 做法 | 工作量 | 功能完整度 | 维护性 |
|---|---|---|---|---|
| **A. 原样部署 StarBot 2.0** | Mirai + qsign + Redis + StarBot | 小（按文档1） | 100% | ⚠️ Python 分支停维 + 风控风险 |
| **B. 升级 StarBot 3.0（Java）** | 等作者 Java 重构版 | 小（待发布） | 待定 | ✅ 官方维护方向（用户已排除） |
| **C. nonebot2 + 官方适配器重写** | 弃 StarBot，用 `nonebot2` + `nonebot-adapter-qq`，B 站抓取逻辑参考 StarBot 重写 | 中-大 | ~70%（无 @全体、群配置改 openid） | ✅ 活跃维护（适配器 1.6.5，2025-07） |
| **D. 官方 API 精简推送** | 用 botpy 直接写，只做开播主动推送 + 被动查询 | 中 | ~50% | ✅ 但功能少 |
| **E. 混合架构** | Mirai 做主动推送（保 @全体/图片），官方 API 做合规命令 | 大 | 100% | ⚠️ 仍依赖 Mirai（与"弃 Mirai"冲突） |

---

## 八、推荐路径与工作量

### 推荐方案 C：`nonebot2 + nonebot-adapter-qq` 重写

**理由**：
- 用户明确"弃 Mirai""只用 2.0（Python）"——nonebot2 是 Python 生态最活跃的 bot 框架，`nonebot-adapter-qq` 是官方 API 的成熟适配器（256 stars，38 个 release，2025-07 仍在更新）。
- 支持群聊/单聊/频道/私信，WebSocket + Webhook 双模式。
- B 站数据抓取可参考 StarBot 的 `bilibili-api` 调用思路，但消息层全新，不受 Ariadne 历史包袱拖累。

### 模块映射（StarBot → nonebot2 重写）

| StarBot 模块 | 重写对应 | 复用度 |
|---|---|---|
| `core/room.py`（直播弹幕 WS） | 独立 asyncio 任务，几乎可原样移植 | 高 |
| `core/dynamic.py`（动态爬虫） | 独立任务，可移植 | 高 |
| `core/user.py`（B 站 API） | 可移植 | 高 |
| `core/live.py`（推送逻辑） | 重写消息构建部分 | 中 |
| `core/sender.py`（发送） | 全部重写为官方 API 调用 | 低 |
| `core/bot.py`（入口） | 换成 nonebot2 启动 | 低 |
| `commands/`（命令） | 用 nonebot2 的 matcher 重写 | 低 |

### 关键改造点

1. **群标识**：推送配置从"QQ 群号"改为"群添加 bot 后记录的 `group_openid`"。需写一个"群绑定"命令：bot 被拉进群时捕获 `GROUP_ADD_ROBOT` 事件，存 openid。
2. **@全体**：无法实现。改为 @订阅用户（维护 `user_openid` 订阅列表），或纯文本通知。
3. **图片推送**：动态图片先调富媒体上传接口拿 `file_info`，再 `msg_type=7` 发送；注意 file_info 的 TTL，缓存短期复用。
4. **主动消息开关**：部署文档里提示每个群的群主去 QQ 客户端开「机器人主动在群聊内发言」。
5. **IP 白名单**：部署服务器 IP 要填进开放平台白名单。

---

## 九、下一步建议

1. **先沙箱验证关键假设**：在 q.qq.com 注册机器人 → 配沙箱群 → 实测：① 群主动消息能否发；② @全体是否真的不支持；③ 图片上传+发送流程。
2. **若验证通过**，按方案 C 搭 nonebot2 骨架，先跑通"开播 → 主动推群消息"最小闭环。
3. **若 @全体是刚需**，则方案 C 无法满足，需重新考虑是否回到方案 A（Mirai）或等方案 B（3.0）。

---

## 附：关键参考链接

- StarBot 部署文档：https://bot.starlwr.com/depoly/document
- StarBot 源码（python 分支）：https://github.com/Starlwr/StarBot/tree/python
- QQ 官方 API 启动接入：https://bot.q.qq.com/wiki/develop/api-v2/dev-prepare/getting-started.html
- 消息收发概述（配额）：https://bot.q.qq.com/wiki/develop/api-v2/server-inter/message/overview.html
- 发送群聊消息：https://bot.q.qq.com/wiki/develop/api-v2/autogen/api/v2_groups_group_openid_messages.post.html
- nonebot-adapter-qq：https://github.com/nonebot/adapter-qq
- botpy（Python 官方 SDK）：https://github.com/tencent-connect/botpy
