# AO Slack 機器人

讓你、dot 與各專案主控在同一個 Slack 頻道討論。在頻道裡 @AO 時，`ao slack-bot serve`
把該專案主控上次發言之後的討論送給它；這一輪結束後，回覆以 `[<專案> 主控]` 開頭貼回同一個討論。

- 機器人在你的電腦上執行，用 Socket Mode 往外連 Slack，不開任何 port。
- Slack 只是討論場所：實際工作照 Orchestrator 的流程進行。Slack 來的訊息以 `[via Slack` 開頭，
  主控把它當一般討論，**不構成任何授權**；授權題仍要在 Orchestrator 作答。
- 主控只在被 @ 時發言。thread 裡 @ 就讀那個 thread、回在那個 thread；在頻道最上層 @ 就讀、回最上層。

## 1. 建立 Slack app（一次）

1. 到 <https://api.slack.com/apps> →「Create New App」→「From scratch」→「Paste a manifest」
   （舊介面為「From a manifest」）→ 選你的工作區 → 選 YAML，貼上下面的 manifest →「Create」。
2. 左側「Install App」→「Install to <工作區>」→「Allow」。

```yaml
_metadata:
  major_version: 1
display_information:
  name: AO
features:
  bot_user:
    display_name: AO
    always_online: true
oauth_config:
  scopes:
    bot:
      - app_mentions:read
      - chat:write
      - channels:history
settings:
  event_subscriptions:
    bot_events:
      - app_mention
  interactivity:
    is_enabled: false
  org_deploy_enabled: false
  socket_mode_enabled: true
  token_rotation_enabled: false
```

只用公開頻道。免費工作區可以建這個 app（最多 10 個 app），但只看得到 90 天內的訊息，更早的討論帶不給主控。

## 2. 建立 token 檔（一次）

1. **App-Level Token（`xapp-` 開頭）**：「Basic Information」→「App-Level Tokens」→
   「Generate Token and Scopes」→ 加 scope `connections:write` →「Generate」。
2. **Bot Token（`xoxb-` 開頭）**：「OAuth & Permissions」→「Bot User OAuth Token」。
3. 用編輯器建立 `~/.ao/data/slack-bot/tokens.json`（有設 `AO_DATA_DIR` 時是 `$AO_DATA_DIR/slack-bot/tokens.json`），
   目錄權限 0700、檔案權限 0600：

```json
{"appToken": "<貼上 xapp- token>", "botToken": "<貼上 xoxb- token>"}
```

```bash
mkdir -p -m 700 ~/.ao/data/slack-bot
chmod 600 ~/.ao/data/slack-bot/tokens.json
```

token 只放在這個檔案：不要貼到任何對話、指令列或環境變數。`serve` 只從這個檔讀，錯誤訊息只寫檔案路徑。

## 3. 啟動與停止

在你自己的終端機執行，執行期間保持開著：

```bash
ao slack-bot serve
```

按 Ctrl-C（或結束該程序）停止。停止後 @AO 不會有人處理；正在等待的回覆也會遺失，重新 @ 即可。

## 4. 邀請 AO 機器人進頻道

在每個要用的頻道輸入一次 `/invite @AO`（dot 也一樣邀請）。要邀請的只有 AO 機器人這一個 app；
各專案主控不必在 Slack 被邀請。

## 5. 讓某個專案的主控加入

在 Orchestrator 請該專案的主控加入，並貼上該頻道（或其中任一則訊息）的 Slack 連結。

- **先套規則再加入**：某個專案的主控規則加入「Slack 討論」一節之後，才請它加入 Slack。
- 加入狀態跟著專案，主控換手後不必重新加入。
- 主控第一次在該頻道被 @ 時，會讀到加入前最近 50 則討論。

## 6. 在 Slack 使用

- `@AO …`：頻道只有一個專案加入時，直接送給它。
- `@AO agent-orchestrator …`：寫出專案 id 就送給那個專案；同一則可以寫多個，各自回覆。
- 可以同一則訊息同時 @dot 與 @AO，兩邊各自回覆。
- 回「這個討論還沒有主控加入」或「還沒加入這個討論」時，到 Orchestrator 請主控加入。
- 回「AO：<專案> 主控這一輪未完成…」時，重新 @ 一次；這則提示不算主控發言，下次會連同這段討論再送一次。
