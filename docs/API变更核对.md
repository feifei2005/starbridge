# QQ 官方 API v2 变更核对（2026-08-09 → 2026-11-15）

StarBridge 上一次对齐文档是在 2026-08-09（v2.6.2）。
本文是 2026-11-15 重新核对 [官方 API v2 文档](https://bot.q.qq.com/wiki/develop/api-v2/) 的结论。

## 一、官方变更记录（原文摘录）

来源：<https://bot.q.qq.com/wiki/develop/api-v2/changelog.html>

| 日期 | 变更 | 对 StarBridge 的影响 |
|---|---|---|
| 20261028 | 群聊/单聊新增**图文卡片消息**（`msg_type=8` + `card.type=tuwen`） | 未接入。StarBot 只发文本和图片，走 `msg_type=0`/`7` 已够用 |
| 20261026 | 群聊文本、markdown 支持 `<qqbot-at-everyone />` @全体成员；机器人需为群管理员，每群每天 1 次 | **已接入**，见下文 §2 |
| 20261021 | 新增**素材管理**：图片上传平台后可用 `qqbot-media://` 在 markdown 里引用 | 未接入。StarBot 的图片走富媒体上传（`msg_type=7`），不依赖公网 URL，本就绕开了这个坑 |
| 20260916 | `/v2/generate_url_link` 字段修正；消息事件 `ark_type` 增加 `picture` | 无影响（未使用） |
| 20260903 | 群管理新增：群成员列表、群成员信息、批量移除、黑名单查询/操作 | 未接入。见 §3，接口仍为内邀白名单 |
| 20260812 | 新增自定义菜单、指令面板管理接口 | 无影响（未使用） |
| 20260810 | ① 接口域名统一为 `api.bot.qq.com` ② markdown 新增 `force_verify_image_resource` ③ 群禁言接口 ④ 入群申请审批 + 入群申请事件 | ① 早已是 `api.bot.qq.com`，无需改动 ②③④ 未使用 |

## 二、本轮代码跟进

### 1. `@全体成员`

旧实现把 AtAll 硬编码降级成文本 `@全体成员（QQ 官方机器人不支持 @全体）`，这条结论在 20261026 之后已经过期。

现在新增 `behavior.at_all_mode`：

- `tag`（默认）：`<qqbot-at-everyone />`
- `text`：回落到 `at_all_text` 的旧文案
- `off`：丢弃 AtAll

### 2. `@指定成员` 写法

官方文档（`server-inter/message/trans/text-chain.html`，2026-10-26 更新）明确：

- 新格式：`<qqbot-at-user id="member_openid" />`
- 原文："协议：`<@userid>`、`@everyone` 即将弃用，请使用上述最新格式"
- 但群聊场景下，`@用户` 标签**只有 markdown 消息渲染**（`@全体成员` 才是文本/markdown 都支持）

所以新增 `behavior.at_user_mode`：

- `legacy`（默认）：继续用 `<@openid>`，行为与线上一致，官方仍认
- `markdown`：改用 `<qqbot-at-user id="" />`，含 @ 的文本自动按 `msg_type=2` 发送

默认取 `legacy` 是为了保证升级零风险；等确认 markdown 排版观感可接受后再切。

### 3. 机器人自身群身份

StarBot 发 `@全体成员` 之前会先 `get_member(群号, 机器人QQ)`，权限低于管理员就直接剥掉 AtAll。

而官方**没有**可靠的"查询机器人自己群身份"接口：

- `/v2/groups/{group_openid}/members/{member_openid}`：页面写明"该能力正在内邀接入中"，错误码 11253 表示仅白名单机器人可用
- 群成员列表同理

因此新增 `/设置机器人权限 管理员|群主|成员` 命令（全局管理员或本群群主/管理员可执行），
把结论写进映射存储的 `bot_permission` 字段；`groupList` / `memberInfo` / `memberList` 都读它。
未声明时回落到 `behavior.bot_permission`（默认 `MEMBER`，即不假装管理员）。

另外 `GROUP_DEL_ROBOT`（机器人被移出群）会把它重置回 `MEMBER`，避免残留的管理员声明导致发送失败。

### 4. 新增事件处理

`GROUP_AND_C2C_EVENT`（`1 << 25`）本来就覆盖这些事件，只是之前没处理直接丢掉了：

| 事件 | 现在的处理 |
|---|---|
| `GROUP_ADD_ROBOT` | 立即登记群 OpenID 并打日志（方便随后 `/绑定群`） |
| `GROUP_DEL_ROBOT` | 重置机器人群身份为 MEMBER |
| `GROUP_MSG_RECEIVE` / `GROUP_MSG_REJECT` | 记录群管理员开启/关闭了主动消息推送 |
| `C2C_MSG_RECEIVE` / `C2C_MSG_REJECT` | 记录用户开启/关闭了主动消息推送 |
| `FRIEND_ADD` / `FRIEND_DEL` | 记录好友关系变化 |

主动消息被关掉是 `40034105` 的根因，有了这两条日志就能直接从 StarBridge 侧定位。

## 三、核对过但确认无需改动的部分

- **鉴权**：`POST https://api.bot.qq.com/app/getAppAccessToken`，body `{appId, clientSecret}`，
  头 `Authorization: QQBot {token}`，`expires_in` 7200 秒，过期前 60 秒内取新值。与现有实现一致。
- **网关**：`/gateway` 拿 `wss://api.bot.qq.com/websocket/`；op 10 Hello → op 2 Identify
  （`token/intents/shard/properties`）→ op 1 心跳（`d` 为最新 `s`）→ op 6 Resume。
  `shard` 仍为 `[0,1]` 即可。intents `1 << 25` 未变。
- **发消息**：`POST /v2/groups/{group_openid}/messages`、
  `POST /v2/users/{user_openid}/messages`；`msg_type` 0/2/7（+8 新增）；`msg_id`+`msg_seq` 去重规则未变。
- **频控**：群被动 5 分钟 5 次、单聊 60 分钟 4 次；群主动 60 qpm（未认证 30 qpm）、每群每天 1000 条。
  与现有 1.1s/3.1s 的发送间隔兼容。
- **事件体**：`GROUP_AT_MESSAGE_CREATE` 已包含 `member_role`（member/admin/owner）、
  `mentions`、`attachments`、`message_scene.ext[msg_idx]`，现有解析已覆盖。

## 四、未接入的能力（按价值排序）

1. **图文卡片 `msg_type=8`**：适合发直播封面+标题+链接的卡片，比"文本+图片两条"更整齐。
   但 StarBot 的消息模板是纯文本占位符，改成卡片要动 StarBot 侧，暂不做。
2. **素材管理 `qqbot-media://`**：只在 markdown 里引用图片时有意义；现在的富媒体上传路径已经不需要公网 URL。
3. **群成员管理 / 禁言 / 入群审批**：接口为内邀白名单（11253），拿到权限前无法验证，不写死代码。
4. **单聊流式消息**：StarBot 没有流式输出场景。
5. **`message_reference` 引用回复**：官方回复的引用需要用 `ext_info.ref_idx`，Mirai 的 `quote` 语义不同，
   且 StarBot 的推送基本不带 quote，收益低。

## 五、`bot_state` 与 @全体成员（2026-11-18）

`GET /v2/groups/{group_openid}/bot_state` 返回：

```json
{"member_openid":"…","joined_at":"…","allow_proactive_msg":true,
 "recv_msg_setting":"all","member_role":"admin"}
```

`member_role` 是**机器人自己**在该群的身份，比"群成员信息接口"（仍是内邀，11253）可用，
因此 StarBridge 改为每 10 分钟遍历所有已绑定群拉一次 `bot_state`，把 `member_role`
写进映射的 `bot_permission`（member→MEMBER、admin→ADMINISTRATOR、owner→OWNER）。

为什么必须这么做：StarBot 在 `core/sender.py` 里用 `get_member(群, 机器人QQ)` 取到的
`permission` 判断能否发 `AtAll`，小于 Administrator 就剥掉 AtAll 并改发
`NO_PERMISSION_MESSAGE`。而 StarBridge 早期只在 `/设置机器人权限` 手动声明时才有值，
未声明的群一律回落到 `behavior.bot_permission`（默认 MEMBER）——于是机器人在 QQ 侧
明明是管理员，推送里也永远 @不到全体。2026-11-18 一次校准就修正了 19/20 个群。

两条约束：

- 手动 `/设置机器人权限` 仍然可用，但会被下一轮校准按 QQ 真实身份覆盖；
- 未知的 `member_role` 取值一律跳过，不写库，避免把已有声明误降级成 MEMBER。
