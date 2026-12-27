# robot/ —— 压测与冒烟测试客户端

用 Go 写的无界面游戏客户端。它走和真实客户端完全相同的路径(HTTP 网关 → gate → 各服务),
用来做两件事:**压测**(成千上万个机器人同时在线)和**端到端冒烟**(跑一遍某个功能的完整流程,
对结果做断言)。

## 运行

```powershell
dev.bat robot                              # 编译并用默认配置 etc/robot.yaml 运行
dev.bat robot robot\etc\chat_smoke.yaml    # 指定配置

cd robot && go run . -c etc/robot.yaml     # 直接运行
```

唯一的命令行参数是 `-c <配置文件>`,跑什么由配置里的 `mode` 决定。

## 网关与选区

当前 Gate 分配只走 HTTP，配置要求 `gateway_addr` 非空，不再有 gRPC 分配或 `gate_mode` 分支。

```yaml
gateway_addr: "http://127.0.0.1:8081"
zone_id: 0
```

显式配置非零 `zone_id` 时直接向该区分配，不请求 server-list；配置为 0 时先以 5 秒超时读取
`GET /api/server-list`，选择响应中第一个推荐区，否则取第一项。请求、读取、解码失败或列表为空时，
机器人仍会尝试传 0，但当前 Gateway 在调用 login 前要求正区号，这个回退无法取得 Gate 票据；已知目标区时可显式指定区号，避开列表读取。当前自动选择不筛区服状态、不按负载排序，
也不单独检查 server-list 的 HTTP 状态，不能解释成“选择首个可进入区服”。默认样例实际为 `zone_id: 1`。

通用登录与选区入口是 `main.go` 的 `resolveGateAddrLocal` / `resolveGateViaHTTPLocal`；选区只保存在本次局部变量，
不回写 `cfg.ZoneID`。跨区或指定区验收应显式配置区号。`gate.go` 旧函数链没有当前外部调用者，不能把两份实现视为等价入口；
本次只整理文档，不清理该代码。旧 `deploy/k8s/robot_stress.ps1` 模板仍含 gRPC／空 Gateway 配置，不能直接当作当前可运行配置。

`asset-arrival-prepare` 使用独立分配入口并要求显式非零区号，不经过这条自动选区链。

分配后的持票查询与恢复由 `AssignGateWithQueue` 处理，契约见[开服削峰设计 §11.5](../docs/design/open-server-rate-limit-design.md)。

## 传输方式

缺省走 TCP,与原生客户端相同。微信 / 抖音小游戏只有 WebSocket,gate 与 battle 的客户端端口两种连接都接
([设计](../docs/design/minigame-websocket-gate.md))。要让机器人走小游戏那条路,在任意一份配置里加:

```yaml
transport:
  kind: websocket             # 缺省 tcp
  require_advertised: false   # true = 服务端没下发 WebSocket 地址就失败,不回落到直连;经边缘验证时打开
  dial_addr: ""               # 实际拨的 host:port,握手的 Host 与 TLS 的 SNI 仍按下发地址;边缘域名在本机解析不到时用
  insecure_skip_verify: false # 不校验边缘证书,只给自签证书的测试环境
```

- 对所有模式生效:登录、跟随重定向(msg 124)、战斗直连、地域测速、`heartbeat-idle-smoke` 的裸连接都按它连。
- 地址:服务端下发了就用下发的(assign-gate / queue-status 的 `gate_ws_url`、msg 124 的 `target_ws_url`、战斗分配与测速目标的
  `ws_url`);没下发时直连 `ws://<ip>:<端口>/`。本机栈没有边缘、节点也不自报地址,靠这条回落就能跑。
- 后三项只在 `kind: websocket` 下有效,写了却没选 websocket 会拒绝启动(否则等于悄悄测了 TCP)。
- 机器人直接在 WebSocket 上收发,一个客户端帧一条二进制消息,与 Unity 客户端相同;冒烟与压测都可以用。
  连接是仓内的 `pkg/wire_conn.go`(由 `muduoclient` 的连接搬来,只把「怎么拨号」换成可注入的),传输选择在 `pkg/transport.go`。

## 模式

| `mode` | 做什么 |
|--------|--------|
| `currency-topup` | 仅本地开发服，按明确的账号与已有角色ID补银两；独占回执防止重复批次，逐人核对余额与重登结果。配置见 `etc/currency_topup.yaml`，口令从 `LOGIN_DEV_PASSWORD_SHARED_SECRET` 环境变量注入；任何超时均停止，不能盲目重发。 |
| `stress`(默认) | 大量机器人并发登录、进场景、按 AI 策略行动 |
| `login-test` | 登录场景测试集:重连、顶号、超时等,跑完即退出 |
| `battle-smoke` | 两个机器人匹配并打完一场回合制战斗 |
| `attribute-smoke`、`pet-smoke` | 属性加点、宠物 |
| `pet-acquisition-smoke` | 本地开发服普通宠物获取：每次独立新测试账号，商店22种报价、购买扣款/重试幂等、野外config4直连捕捉、持久结算及重登回执验证（`etc/pet_acquisition_smoke.yaml`）；GM仅准备测试等级与银两 |
| `equip-smoke`、`equip-forge-smoke` | 装备随机属性与穿脱;装备强化、宝石镶嵌与取下(两条冒烟各用各的账号,强化不可逆) |
| `craft-proxy-smoke` | 找宗师代制技能书:每次两个新账号,一个用 GM 发的残页和银两亲自制书到宗师档并开摊,另一个下单;核没开摊 / 不存在的宗师被拒、愿付上限低于报价被拒、宗师下线后按摊位目录里的条款成交(署名与扣款)、原样重发按重放作答、收摊后被拒(`etc/craft_proxy_smoke.yaml`;GM 只用来备料,scene 要是 dev 运行模式) |
| `chat-smoke`、`friend-smoke`、`guild-smoke`、`team-smoke`、`trade-smoke` | 聊天、好友、帮会、组队、交易 |
| `mail-smoke` | 邮件:直连 MailAdmin 发系统 / 定向 / 带附件三封,两区读信、删信、领取未开放与 S2C 方法不可调(`etc/mail_smoke.yaml`;mail 与 robot 要拿到同一个 `MMORPG_MAIL_ADMIN_TOKEN`,取法见该文件头) |
| `rank-smoke` | 排行榜:两区各一人跨区打一局 1V1,轮询到写榜后核分数方向、名次、跨区名字补全与未上榜的 self;可选核 gate 限流(`etc/rank_smoke.yaml`;前提是本机 match 打开评分快照发布,见该文件头) |
| `team-backfill-smoke` | 队伍补位匹配:2 人队选「凑满 3 人」+ 1 个路人单排,验证队员取消 / 名单变化整队退出、补位成组同场开战(`etc/team_backfill_smoke.yaml`) |
| `pvp-team-smoke` | 人数档真人 PVP 计分组排(1V1～5V5)14 种情况:组队凑人与分边、车队对等的等待、评分窗口与按分平衡、5V5 不收 4 人队、组队评分差上限、按模式结算上榜(`etc/pvp_team_smoke.yaml`;先 `phase: prepare` 写评分夹具、`go/match/cmd/ratingfixture` 写库,再 `phase: run`,见该文件头) |
| `team-follow-smoke` | 组队跟随:入队即被带到队长身边、可见性重建、双向移动广播;`client_follower: true` 时由机器人当队长、真实客户端当队员,验走路跟随 |
| `travel-smoke` | 跨区场景传送往返 |
| `channel-smoke` | 玩家主动切线:列出分线、切到同图另一条线、冷却与拒绝(地图只有 1 条线时打印 SKIP,不算失败) |
| `sync-smoke` | 落地恢复的按域版本摘要:登录取摘要、好友申请只让对应域 +1、短重连后摘要原样延续、实体就绪前发请求不致崩溃(跨区落地腿可选,缺省关) |
| `merchant-smoke` | 神秘商人:查到他在哪条线、切过去、走到旁边、购买、限购与各种拒绝(商人不在场时打印 SKIP,不算失败) |
| `mall-arrival-smoke` | 官方商品到账(D-17):下单(同号重发幂等)→ 错金额付款被商城拒 → dev 模拟渠道付款 → 等订单已发货 → 背包正好多出应得数量、不重复发、重登仍在(`etc/mall_arrival_smoke.yaml`;要先起 java/mall_game 并跑 `etc/mall_arrival_smoke_seed.sql`,见该文件头) |
| `heartbeat-idle-smoke` | gate 客户端心跳判死:停发心跳后 gate 在 30s 内关连接(另用一条裸 TCP 量时刻),同账号重登接回断线保留里的同一个实体、旧连接没被顶号踢(`etc/heartbeat_idle_smoke.yaml`,约 45 秒) |
| `currency-crash-snapshot` | 货币崩溃窗口验证用的单次登录快照 |

`guild-smoke` 除了建帮、管理,还按配置跑四段:捐献 / 升级 / 商店(`economy`)、灯会 / 团圆(`activities`)、同道历练(`trial`)、帮战(`war`:约战 → 点选 → 挂牌直打 → 结算 → 江湖恩怨录)。灯会、团圆、同道历练在配表里停用,`activities` 和 `trial` 现在关着。

每种模式在 `etc/` 下都有对应的配置样例。

### 给已有开发角色补银两

`currency-topup` 用于本地开发服，网关必须是 `http://127.0.0.1:<端口>`，`zone_id` 必须明确且非零。
它按顺序登录 `currency_topup.targets` 中的账号，只选择对应 `player_id` 已有角色；账号下有多个角色时也不会改选第一名，找不到指定角色就停止，不会建角。
账号仅限 `dev_`、`robot_` 前缀，并仍须通过服务器正常开发密码认证及 GM 开关。该模式只发送银两类型的 `GmAddCurrency`，不升级、不发材料、不购买物品。

复制 [etc/currency_topup.yaml](etc/currency_topup.yaml) 到本次运维目录，填入已核对归属的目标列表。保持 `robot_count: 1`、`auth_type: password`，关闭 HTTP 登录和 AI。
`currency_topup.amount` 是每名角色本次增加的正数，不是最终余额；例如 `100000` 表示每人增加十万银两。
`targets` 每项必须同时填写 `account` 和完整的 `player_id`，同一角色不能重复列出；整理清单时用字符串保留 64 位 ID，避免经过 JavaScript 浮点数损失精度。

共享口令由受控执行器注入 `LOGIN_DEV_PASSWORD_SHARED_SECRET` 环境变量，样例中的 `password` 保持空，不将口令写入 YAML、命令行或日志。
在 `robot/` 目录运行已编译的机器人程序，例如：

```powershell
& ../build/verification/currency-topup.exe -c ../build/verification/currency-topup-reviewed.yaml
```

每批开始前确定一个**固定且尚不存在**的 `currency_topup.receipt_path`，建议使用运维目录下的绝对路径。
程序以独占创建方式打开 JSONL 回执；文件已存在就拒绝整批，发放前先写入并同步 `grant_intent`，收到明确成功回包再记 `grant_acknowledged`。
随后核对银两准确增加、其它币种不变，正式离场并重登同一角色再次核对，成功记录 `relogin_verified`；所有目标完成才写 `batch_complete` 并输出 `CURRENCY_TOPUP_OK`。

这个回执用于阻止同批次误重跑，GM 发钱 RPC 本身没有本工具可用的幂等请求号。
遇到超时、断线或余额不符，程序立即停止且不自动重发；先按回执中的角色、时间和前后余额核对存档及货币流水。
`grant_intent` 没有后续成功记录也可能已经到账，不能据此再次发放。不要删除回执或仅更换文件名重跑整批；只有确认尚未发放的目标，才可另行准备经过核账的新清单。

## 目录

```
robot/
├── main.go                 入口:读配置,按 mode 分发
├── *_scenario.go           各冒烟模式的流程与断言
├── login*.go、http_*.go    登录与网关 HTTP 调用
├── config/                 配置结构
├── etc/                    各模式的配置样例
├── pkg/                    GameClient:TCP 连接、编解码、跨区重定向
├── logic/
│   ├── ai/                 行为策略
│   ├── gameobject/         机器人侧的玩家状态
│   └── handler/            服务端消息的处理桩(生成)
├── metrics/                压测统计
├── generated/              消息号常量(生成)
└── vendor/                 依赖的本地副本
```

带 `vendor/` 是因为 `go.mod` 把协议与公共库 `replace` 到了 `../go/proto`、`../go/shared`,
以 `robot/` 为上下文构建镜像时拿不到这两个目录,所以用 `-mod=vendor` 构建。改了 `go/proto` 或
`go/shared` 之后要在这里重跑 `go mod vendor`。

## 压测

压测有固定的前后流程与复盘口径,见根目录 [AGENTS.md](../AGENTS.md) 的"压测纪律"一节;
历次复盘在 [docs/stress/](../docs/stress/)。
