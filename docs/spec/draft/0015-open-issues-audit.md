# go-mumble-server：开放 Issue 审计报告与修复计划

- **审计日期：** 2026-11-24（UTC）
- **审计基线：** 本地和远端 `main`，提交 [`170e1db`](https://github.com/XiaomaiTX/go-mumble-server/commit/170e1dbac352bcd027a713d7fb5f29b4de9fa4cc)
- **范围：** [GitHub 当时的 12 条开放 Issue](https://github.com/XiaomaiTX/go-mumble-server/issues?q=is%3Aissue+is%3Aopen)；协议以 [Murmur v1.5.915](https://github.com/mumble-voip/mumble/tree/v1.5.915) 为参照。已关闭的议题只核对依赖状态，不代表重新完成了安全审计。
- **验证边界：** 基于代码、提交、现有测试与文档做静态审计。当前环境未找到 Go 工具链，未运行 Go 测试或真实 Mumble 客户端。该提交的 [Docker CI 构建成功](https://github.com/XiaomaiTX/go-mumble-server/actions/runs/35728317218)，但该构建不运行 Go 测试。不要把 [旧优先级草案](0010-issue-priority-and-next-plan.md) 或历史测试记录当成本次验证结果。

## 一、结论与优先级

**先保护唯一运行实例、修正注册账号 ID 分配和临时频道生命周期，同时补齐跨 Edge 语音验收。** 不重写已经存在的 Protobuf UDP，不为解决 REST 和文档不一致而开发多虚拟服务器。

在本轮审计范围内，未发现足以定为 **P0** 的开放议题。**P1**：下一维护版或对应的发布门槛；**P2**：应修，排入后续迭代；**P3**：有明确产品或集成需求再做。优先级按实际影响评定，不沿用 Issue 标题里的旧标记。

| Issue | 必要性 / 优先级 | 当前证据与建议 |
| --- | --- | --- |
| [#24 多虚拟服务器](https://github.com/XiaomaiTX/go-mumble-server/issues/24) | **P1 保护默认实例；P2 收敛 API/UI；P3 真多实例** | [运行时](../../../internal/server/server.go#L61-L110)只启动 ID `1`；REST 却能[创建额外记录](../../../internal/handler/server.go#L104-L145)和[删除默认实例](../../../internal/handler/server.go#L390-L411)。静态看，默认实例软删后，[引导](../../../internal/database/bootstrap.go#L11-L34)会尝试用同一主键插入，可能导致列表或重启失败。[在线用户适配器](../../../internal/rest/mumble_adapter.go#L16-L25)也没有按实例过滤。选单实例产品化，多个 Edge 仍可接入同一逻辑服务器。 |
| [#11 临时频道](https://github.com/XiaomaiTX/go-mumble-server/issues/11) | **P1，必须修** | [创建](../../../internal/mumble/handlers.go#L2030-L2045)走 `MakeChannel`，不自动移动创建者；[频道管理器](../../../internal/channel/manager.go#L260-L301)仍写 SQLite。已有[清理](../../../internal/channel/manager.go#L595-L628)，但普通[本地断线](../../../internal/mumble/localedge.go#L63-L84)和[远端断线](../../../internal/mumble/remoteedge.go#L161-L191)先清理、后移除用户，最后一人还可能被计入。现有清理也不广播 `ChannelRemove`。 |
| [#16 原生 UserList](https://github.com/XiaomaiTX/go-mumble-server/issues/16) | **P2 补原生管理；P1 先处理注册 ID 分配** | [原生编解码](../../../pkg/mumble/protocol/messages/remaining.go#L796-L800)和[处理器](../../../internal/mumble/handlers.go#L2506-L2510)均是空实现。现有 REST [按 `MAX(user_id)+1` 分配](../../../internal/handler/registered_user.go#L81-L99)，注销用[软删除](../../../internal/handler/registered_user.go#L166-L184)；最大 ID 静态上可能被复用，而 [ACL 组](../../../internal/acl/group.go#L190-L199)仍按数字 ID 匹配。先验证并保证不复用，再开放原生写入。 |
| [#22 Protobuf UDP](https://github.com/XiaomaiTX/go-mumble-server/issues/22) | **P1 语音发布门槛；不重写** | [`7ced3af`](https://github.com/XiaomaiTX/go-mumble-server/commit/7ced3af)已接入双格式音频、Ping、TCP 回退；[真实客户端清单](0013-mumbleudp-audio-validation.md#L46-L95)仍未记录通过。混合加密时[本地不回 UDP Ping](../../../internal/mumble/handlers.go#L230-L255)，[远端会回](../../../internal/edge/edgeruntime.go#L408-L428)，尽管[远端下行](../../../internal/edge/edgeruntime.go#L473-L499)能按 `ForceTunnel` 走 TCP。改为跟踪客户端互操作和本地/远端一致性。 |
| [#23 版本宣告](https://github.com/XiaomaiTX/go-mumble-server/issues/23) | **随 #22 验收；不单独改默认版本** | [服务端](../../../internal/edge/clientruntime.go#L134-L149)已同时发送 `VersionV1/V2=1.5.0`，有按连接的协商路径。现有[分布式集成测试](../../../internal/app/distributed_integration_test.go#L72-L134)验证登录和同步，未断言实际版本数值及 UDP 音频。验收宣告和实际协商一致，尤其是回退时。 |
| [#12 ChannelState 字段存在性](https://github.com/XiaomaiTX/go-mumble-server/issues/12) | **P2，应修；前置到 #11/#13** | [持久层](../../../internal/channel/manager.go#L306-L347)已有指针更新选项，但[原生编解码](../../../pkg/mumble/protocol/messages/channel.go#L44-L105)和[入口](../../../internal/mumble/handlers.go#L2030-L2068)仍丢失空描述、零位置和零人数上限；缺失 `channel_id` 也与显式根频道 `0` 混为一谈。 |
| [#13 频道移动](https://github.com/XiaomaiTX/go-mumble-server/issues/13) | **P2，应修** | wire 已能表达 `parent=0`，[原生更新](../../../internal/mumble/handlers.go#L2047-L2142)没有重挂载路径；排在 #11/#12 后。 |
| [#15 原生 ACL](https://github.com/XiaomaiTX/go-mumble-server/issues/15) | **P2，应修** | [原生入口](../../../internal/mumble/handlers.go#L2382-L2395)只回固定继承值；[REST](../../../internal/handler/acl.go#L136-L187)已有存储事务。基础 ACL/Group 议题 [#3](https://github.com/XiaomaiTX/go-mumble-server/issues/3)、[#4](https://github.com/XiaomaiTX/go-mumble-server/issues/4)、[#5](https://github.com/XiaomaiTX/go-mumble-server/issues/5) 已关闭，复用现有 evaluator。 |
| [#18 UserStats](https://github.com/XiaomaiTX/go-mumble-server/issues/18) | **P2，分阶段修** | [处理器](../../../internal/mumble/handlers.go#L2455-L2469)只回 session，[远端 Edge](../../../internal/edge/edgeruntime.go#L78-L81)未接入业务指标上报。先补基础诊断，再按 [Murmur 可见性](https://github.com/mumble-voip/mumble/blob/v1.5.915/src/murmur/Messages.cpp#L2259-L2342)返回敏感字段；不把新版 rolling stats 算作 v1.5.915 硬门槛。 |
| [#26 SuperUser ID 0](https://github.com/XiaomaiTX/go-mumble-server/issues/26) | **P2 修目录边界并文档化；完整 ID 0 支持延期** | [ACL](../../../internal/acl/evaluator.go#L109-L124)检查显式 `IsSuperUser`，不是按用户名直接授予权限；[本地目录](../../../internal/mumble/identity_authority.go#L42-L75)却可能把匿名 `0` 纳入查找，[外部 Authority](../../../internal/identity/external_http.go#L172-L177)明确拒绝 `0`。当前把匿名、稳定 ID 和平台管理员区分开，不引入特权账号迁移。 |
| [#20 插件数据](https://github.com/XiaomaiTX/go-mumble-server/issues/20) | **P3，延期** | [中继](../../../internal/mumble/handlers.go#L2524-L2528)尚未实现，[解码器](../../../pkg/mumble/protocol/messages/remaining.go#L748-L794)也不支持官方 packed 收件人格式。普通语音不依赖该能力。 |
| [#21 ContextAction](https://github.com/XiaomaiTX/go-mumble-server/issues/21) | **P3，延期** | [当前没有动作处理](../../../internal/mumble/handlers.go#L2512-L2522)。[官方](https://github.com/mumble-voip/mumble/blob/v1.5.915/src/murmur/Messages.cpp#L2063-L2079)也不处理客户端入站 `ContextActionModify`；实际缺口是菜单动作的目标校验和回调。 |

## 二、实施顺序与验收

### 第一批：稳定性与语音发布门槛

1. **#24：单逻辑服务器。** 保留 `GET /api/v1/servers` 数组结构，只列 ID `1`。路由统一检查实例作用域，非法 ID 返回 `400`、有效但非 `1` 返回 `404`；创建额外实例、删除默认实例返回 `409` 和稳定错误码。若 ID `1` 已软删，在启动事务中恢复原行，保留原配置和证书，不删除历史额外实例。移除 [Web 创建入口](../../../frontend/src/pages/servers/index.vue#L5-L16)，同步更新 [OpenAPI](../../../api/openapi.yaml#L245-L325)、[英文 README](../../../README.md#L42-L60) 与[中文 README](../../../README.zh-CN.md#L43-L61) 的实例及协议能力描述。**验收：** 旧数据能启动，默认实例不可误删，ID `1` 的正常读写不变，任何非活动实例都不返回实时用户或写入状态。
2. **#16 后端安全前置。** 按实例在一个 SQLite 写事务内分配并创建注册账号；分配上界包含软删记录，活跃 `(server_id, user_id)` 保证唯一。升级先检测历史冲突，不自动重编号。**验收：** 注销再注册、重启、并发创建后 ID 不复用，新账号不继承旧 ID 的 ACL/组。此批不开放原生 UserList 写入。
3. **#12 → #11：频道状态和生命周期。** 沿用 `UserState` 的字段存在性设计：缺 `channel_id` 才创建，显式 `0` 指根频道；未传字段不改，空描述和零值能写入并广播，拒绝空频道名；`max_users=0` 维持本项目“不限”语义，`temporary` 仅创建时生效。永久频道先提交 SQLite 再更新内存和广播。临时频道只存 Core 内存，使用 `MakeTempChannel`、禁止临时父级、移动创建者；换频道、正常断线、踢出、Edge 失联后在成员状态提交后重查是否为空，清理监听并广播一次 `ChannelRemove`。不恢复旧临时记录、不复用旧频道 ID；若预检发现永久频道挂在旧临时频道下，升级前由管理员迁移，不隐式改变 ACL 继承。**验收：** 多端收到相同的零值更新和删频道事件；重启不恢复临时频道；永久频道、链接、监听及 ACL 无回归。
4. **#22/#23 并行验收。** Mumble Desktop `1.5.915` 和官方 `1.4.x`，覆盖 standalone、Core 本地接入、Core 加两台远端 Edge。验证真实 banner、Legacy/Protobuf 混连、双向加密 UDP、Ping、TCP 回退、跨 Edge 转发、重连、位置音频、终止包与监听音量。混合加密行为与本地策略对齐；如需同步，由 Core 下发带会话代次的策略，Edge 只执行传输决策。服务器列表人数/上限以 Core 为准，不按每次 Ping 回查。仅在互操作失败且必须降级时，将版本宣告、协商及编解码一起切换。**验收：** [既有验收记录](0013-mumbleudp-audio-validation.md)补齐提交、客户端版本、拓扑及无敏感数据的通过证据；通过后建议关闭原票，独立缺陷单独跟踪。

### 第二批：原生管理能力与诊断

- **#13 移动频道。** Core 提供统一移动操作，经原生 `ChannelState.parent` 接入；本批不加 REST 移动字段。按 [Murmur](https://github.com/mumble-voip/mumble/blob/v1.5.915/src/murmur/Messages.cpp#L1402-L1440)检查源 `Write`、目标 `MakeChannel`/`MakeTempChannel`、根、循环、整棵子树深度、临时父级和同级重名。同父级为无变化；有效移动提交后才更新树、刷新 ACL 并广播。**验收：** 失败无部分更新；本地与远端客户端、重启前后父子结构一致。
- **#26 边界 → #15/#16。** 维持匿名会话、注册 ID、Web RBAC 与外部身份的边界；目录匹配只返回稳定身份。当前不提供 Murmur 原生 ID `0` 账号，不变更外部 HTTP 契约。分别抽出 ACL 和本地注册账号共享服务，先做授权查询再开放写入。ACL 允许目标或根 `Write`，区分继承与本地项，保留 REST 专有属性；更新事务成功后刷新权限与客户端状态。REST ACL 只追加可选 `inherit_acls`，缺失不改原值。UserList 使用根 `Register`，按稳定 ID 列表、改名、注销本地账号，排除保留 ID `0`；处理在线状态及 ACL/组引用，不写回外部身份权威。**验收：** 原生 UI 与 REST 一致、无权请求被拒绝、失败可回滚、重启仍一致。
- **#18 UserStats。** Local/Remote Edge 采集按 `SessionRef` 标记的限频指标快照，Core 负责聚合和可见性；不跨边界传 socket 或 `CryptState`。按 self、根 `Ban`、目标频道权限裁剪，`stats_only` 不返回详情。新增线协议消息通过 Core/Edge 能力协商，旧 Edge 无数据时省略而不是伪造零。**验收：** 官方 User Information 能显示基础延迟、连接时长及包统计；本地和远端统计正确，敏感字段不越权返回。

### 第三批：有需求再启动

- **#20：** 文档注明未实现。出现插件消费者时，补 packed/unpacked、官方尺寸和速率限制、Core 权威发送者和在线目标去重，验收跨 Edge 中继。
- **#21：** 文档注明未实现。有集成消费者时，在 Core 增加按会话注册/撤销的原生菜单能力与 Go 回调，保留目标字段存在性，校验目标后发布可信 actor/target；不引入 Ice。
- **真多实例和原生 ID `0`：** 仅在产品明确承诺 Murmur drop-in 兼容时另立方案。多个 Edge 不是多个逻辑服务器，Web 管理员也不是 native SuperUser。

## 三、质量门槛与交付边界

- 后续修复先在匹配 CI 的 Go 1.25 + CGO 环境跑基线；每批须通过 `go vet ./...`、`CGO_ENABLED=1 go test -race ./...`。涉及 SQLite 迁移先备份并验证旧库升级；涉及权限、临时频道和语音的变更须覆盖 Local/Remote Edge 与旧会话代次。涉及 Web/OpenAPI 的批次补构建与接口契约测试。
- 本次仅交付审计报告及路线图。不修改业务代码、不变更 GitHub Issue；执行修复或正式关单需另行确认。
