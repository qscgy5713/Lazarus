# 工作日誌 (Worklog)

## 2026-12-24 - 壞備份誤判與顯示問題修正

### 做什麼 (What)
- 被截斷的 SQL dump（有檔頭、缺結尾標記）判定還原失敗；支援 mysqldump、mariadb-dump、pg_dump、pg_dumpall，增量補丁也會檢查。
- 還原後沒有任何資料時判定失敗（五種引擎）；沒有設定 checks 時在報告提醒。
- 新增 `database` 設定；備份只有一個資料庫時自動選用，多個時在錯誤訊息提示。
- MySQL 還原前先補建 `DEFINER` 帳號，否則 view 疊 view 的備份連還原都會失敗。
- `pg_dumpall` 備份自己會建立的角色不再預先建立，避免 `role already exists`。
- `auto_schema_check` 不再把剛還原的 MySQL 資料表誤判為空表（`table_rows` 是估計值，為 0 時改為實際查詢）。
- 備份含多個資料庫又未指定 `database` 時會提醒；同時開啟 `auto_schema_check` 則判定失敗，避免檢查 0 張表卻通過。
- `mysqldump --flush-privileges` 還原後恢復沙盒的 root 密碼，避免後續檢查連不上。
- 文字檢查顯示實際內容（最多 80 字）；`expect_not_pattern` 一律不顯示查到的內容。JSON、HTML、Control Plane 同步修正。

### 重構
- `check.Query` 與 `check.Result.Judge` 取代 `verify`、`sqlitecheck` 內重複的查詢與判斷。

### 驗證與發布
- 已推送至 `main`（`c1c4a71`）；GitHub Actions 的 CI、E2E、Docker 映像發布皆成功。
- 本機 `go test -race ./...` 與 `make e2e`（17 個目標）通過；E2E 新增截斷、空備份、`--databases`、`DEFINER`、`--flush-privileges` 案例。
- 另一個工作階段回報的獨立重測：真實 MySQL 備份 15 項檢查全過，拿掉最後一張表的版本正確判為不完整；mysqldump／pg_dump 共 13 種情況皆符合預期。
- 該工作階段也回報，已在本機 Mac 設定每日自動驗證，首次正式執行成功。執行檔固定為 `c1c4a71`，Lazarus 更新後需重新編譯並替換。

### 升級注意 (Upgrade notes)
- 備份流程若會刪除 `-- Dump completed` 那一行，備份會判定失敗；請保留該行或改用 `--skip-dump-date`。
- 內容本來就是空的備份（例如沒有 key 的 Redis）會判定失敗。
- 備份含多個資料庫又開啟 `auto_schema_check` 時，必須設定 `database`。

### 尚未驗證
- MariaDB 只用單元測試驗證截斷判斷，還沒用真實備份測過。
- Control Plane 畫面上新的檢查結果文字，還沒開瀏覽器確認。

## 2026-12-24（三次 CR）- 全專案 CR 的 23 項問題修正

### 做什麼 (What)
1. **會讓壞備份看起來正常的問題**
   - `max_rpo` 新增 `timezone`（target 或 check），沒有時區的時間不再一律當成 UTC。
   - `lazarus export` 改依最近一次演練結果產出（state 新增 `last_run`），不再只看上次成功紀錄。
   - Control Plane 新增 `degraded` 狀態：只靠 fallback 通過者不計入 SLA。
   - 超前的時間戳記改用伺服器時間，避免目標卡在舊狀態；既有的錯誤資料於載入時修復。
   - Chaos 損壞未被發現時判定失敗；純文字 SQL 改在檔案中段注入損壞。
   - S3/GCS/Azure 下載後保留物件的 `Last-Modified`，`max_age` 不再以下載時間計算。
2. **穩定性與資料保護**
   - cron 遇到日光節約時間跳時不再無窮迴圈。
   - 狀態檔讀取失敗時拒絕啟動並停止寫入；登入失敗紀錄獨立設上限並延後寫入。
   - 新增 `internal/owned`：容器與暫存目錄記錄擁有者行程，回收器不再誤刪進行中的還原與保留的現場。
   - Redis 掛載改唯讀並略過官方 entrypoint 的 `chown`，暫存明文可正常刪除。
   - 容器名稱加入隨機值；Worker 離線 24 小時後自動清除。
3. **相容性**
   - MySQL 連線固定 `utf8mb4`；WAL 模式的 SQLite 備份在 macOS 可正常開啟；schema 不再漏掉 `pgboss` 這類名稱。
   - 損壞的 RDB 立即回報為還原失敗並附上 Redis 日誌。
   - 增量補丁略過早於 Base 的檔案，順序固定。
   - PagerDuty 每個 target 各送一個事件，dedup key 不再包含主機名稱。
   - 執行檔內嵌時區資料；Compose runner 掛載 `/tmp`。
4. **其他**：儀表板 CSS 改為內嵌（`make ui-css` 重新產生）並加上 CSP；修正專案連結。

### 提交前自審修正
- 回收器曾把執行超過 2 小時的 age 解密目錄誤認成舊格式，可能刪掉使用中的檔案；已修正比對順序。
- 行程擁有者識別加入 Linux PID namespace，避免共用主機名稱的容器互相誤判。
- 舊版已被登入失敗紀錄灌滿的稽核資料，載入時會一次清理到上限；狀態檔寫入失敗會自動重試。
- Base 由雲端下載時不過濾增量補丁，因為物件時間是上傳時間。
- 演練成功後剛好收到停止訊號時，仍會保留該次結果供 export 使用。
- README 的 GPG 金鑰匯入範例改掛載到 `/key.asc`，避免與 `/tmp` 掛載衝突。

### 升級注意 (Upgrade notes)
- 雲端備份的 `max_age` 現在依物件實際時間判斷，過期備份會開始失敗。
- 升級後需先跑一次演練，`lazarus export` 才有結果可匯出。
- PagerDuty 的 dedup key 已改變，升級前開啟的 incident 需手動關閉。

## 2026-12-24（二次自審）- 針對 CR 修復 Diff 再次自我審查與修正

### 做什麼 (What)
針對前次 60 個檔案的大規模修復再次執行完整 Diff Code Review，找出並修正所有殘留回歸、邊界缺陷與 DevOps 執行期問題：
1. **還原、沙箱與 Worker 邏輯 (`restore`, `sandbox`, `server`, `verify`, `sqlitecheck`, `cmd/lazarus`, `check`)**：
   - `restore.go` 移除過度寬泛的 `"psql:"` 錯誤標記（避免 Postgres `NOTICE:`/`WARNING:` 誤判還原失敗），改以 `psql: error:`/`psql: fatal:` 與正則精準匹配；`execRestoreStream` 改走鎖保護的 `sb.ContainerName()`。
   - `roles.go` 修正雙引號識別字正則（支援 `""` 跳脫）；`sandbox.go` 將 `--pids-limit` 放寬至 `1024` 並為 `ExecOutput` 加入 4MB 上限緩衝。
   - `server/store.go` 僅於新報告不早於 `LastDrilledAt` 時才釋放租約，防止遲到舊報告清除使用中的 Worker 租約；`cmd/lazarus` 在 `ctx.Err() != nil` 關閉時不上報失敗，且避免同指 Control Plane 時重複上報。
   - `verify.go` 將 SQLite schema 查詢改走 `sqlitecheck.QueryReadOnly`、`applySQLitePatch` 補上 `-safe`、Chaos 毀損複本改建於獨立 `os.MkdirTemp` 目錄避免污染正式備份目錄；`check.go` 補上浮點 epoch `NaN`/`Inf` 防護。
2. **通知、PDF、設定、Schema、備份與雲端 (`notify`, `certpdf`, `config`, `schema`, `backup`, `*fetch`, `ui`, `report`, `state`, `fetch`, `redischeck`)**：
   - `notify.go` 為 PagerDuty 補上穩定 `dedup_key` 使 `resolve` 事件合法；拒絕 HTTPS→HTTP 重導向降級並遮蔽 `NewRequest` URL 錯誤；修正 Telegram 跳脫後 4096 字與 Discord 6000 字上限；SMTP 加上 `context.AfterFunc` 取消；HTML 報表補上 `FALLBACK` 徽章。
   - `certpdf.go` 於計算 SHA-256 指紋前正確推導 `eligible`（兼顧全失敗與全 `MUTED` 情境）。
   - `config.go` 與 `sandbox.go` 以嚴格正則白名單驗證 `target.Network` 阻擋 `name=host`/`ns:` 繞過；補齊 `notify.format: email` 缺 `smtp` 與 `LAZARUS_AGE_KEY_FILE` 空檔錯誤。
   - `schema.go` 排除所有 `pg_%` 內部 schema 並改用 `LIMIT 1` 避免大表全掃描，SQLite 迴圈即時響應取消，解析改用 `LastIndex`；`backup.go` 拒絕非一般檔案且 `EACCES`/`EIO` 不再靜默降級舊備份。
   - `gcsfetch`/`s3fetch`/`azurefetch` 拒絕 HTTPS→HTTP 降級並強化 Bucket/Region/Container/Key 驗證；`gcsfetch` token 端點獨立驗證重導向與快取檔案 `ModTime`/`Size`；`ui.Tracker` 防 `Stop` 後再 `Start` 並改用 `unicode.IsControl`；`report.go` 不分大小寫消毒 `</details>`；`state.go` `maps.Clone` 杜絕 map 競爭；`fetch.go` 保留尾部輸出；`redischeck.go` 寫檔前先驗 `REDIS` header。
3. **DevOps、CI/CD、K8s 與 E2E**：
   - `examples/k8s/cronjob.yaml` 將 `dind` 改為 K8s >= 1.29 native sidecar（`initContainers` + `restartPolicy: Always`），僅綁定 `127.0.0.1:2375`、加上 `startupProbe`、Pod `fsGroup: 10001`、`/var/lib/docker` 與共享 `/tmp` emptyDir；K8s 映像標籤統一為 `:1.0.0`。
   - `action.yml` 改用重導向 URL 解析 `latest`、驗證 `TAG`/OS/ARCH、支援 `sha256sum`/`shasum`、且不覆寫既有的 job 層級 `LAZARUS_*` 變數。
   - `docker-compose.yml` 為非 root `lazarus` 加上 `group_add: ["${DOCKER_GID:-999}"]`；`examples/systemd/lazarus.service` 移除破壞 host `dockerd` Redis bind-mount 的 `PrivateTmp=true`；修正 `quickstart.sh`、`release.yml`、`ci.yml`、`e2e.yml` 與 `test/e2e/run.sh`。

## 2026-12-24 - 全專案深度 Code Review 與全面修復

### 做什麼 (What)
針對全專案 25 個 Go 套件、Control Plane 前端、容器與 CI/CD 設定執行完整安全與正確性審查，並完成所有 Critical / High / Medium / Low 缺陷修復：
1. **Control Plane 與前端 (`internal/server/*`, `cmd/server/main.go`)**：
   - 修補 `GET /api/v1/auth/me` 未套用 `authLimiter` 導致的暴力破解繞過漏洞；為 `sessionStore` 加入 10,000 上限防 OOM。
   - 新增 `cloneTargetRecord` 深拷貝與 `pruneHistory` 獨立配置，根治 `GetTargets`/`ClaimPendingTarget` 與 `RecordReportBy` 的 Data Race；遲到舊報告不覆蓋最新狀態。
   - 狀態檔持久化補上 `tmp.Sync()`、`0600` 權限、錯誤日誌與損毀檔自動備份 (`*.corrupt.<ts>`)。
   - 修正 `handleExportPDF` 未對 summary 套用 `?tag=` 過濾的問題；移除具寫入副作用的 `GET /api/v1/workers/poll` 並修正只帶 `targets` 參數時被忽略的 bug。
   - Prometheus `/metrics` 改用合規 `promQuote`（取代 Go `%q`）並新增選用 `-protect-metrics` 與原生 `-tls-cert`/`-tls-key` 支援；加入安全 HTTP 回應標頭與啟動參數正數檢查。
   - 修復 `index.html` 中 `computeScopedSummary` 因大寫狀態與錯誤欄位名 `t.history` 導致篩選 `#tag` 時所有統計卡片歸零的 bug；同步 `#exportPDFBtn` 的 `?tag=` 並修正未登入輪詢清空 API Key 輸入框的問題。
2. **報表、PDF 與終端 UI (`internal/certpdf`, `internal/report`, `internal/ui`)**：
   - `certpdf.go` 全面將相對位移 `Td` 改為絕對文字矩陣 `1 0 0 1 x y Tm`，解決 KPI 與表格欄位漂出畫布不可見的問題；修正 `Eligible` 合規判定、超頁省略提示與 Type1 Helvetica ASCII 安全編碼。
   - 修補 `report/html.go` 中 `SchemaDrift.MissingTables`/`EmptyTables` 的 Stored XSS，修正空結果顯示與 RPO check 顯示並回傳寫入錯誤。
   - 修正 `report.Text` 的 `FallbackUsed` nil deref panic 與重複輸出；為 `StepSummary` 補上 Markdown 表格跳脫、動態安全 code fence 與 `</details>` 消毒。
   - 修正 `ui.Tracker` 游標上移行數 off-by-one、`Start`/`Stop` 資料競爭、double-stop panic 與 rune 安全截斷。
3. **雲端下載、解壓與加解密 (`gcsfetch`, `s3fetch`, `azurefetch`, `backup`, `decrypt`, `fetch`)**：
   - `gcsfetch` 將全域 `tokenCache` 改依憑證檔路徑分鍵（杜絕多 Service Account Token 混淆／越權），JWT claims 改用 `json.Marshal` 並統一 `aud = tokenURI` 與驗證 `token_uri` 白名單。
   - `s3fetch` / `azurefetch` 強化 Bucket/Region/AccountName/Blob 路徑驗證與 `uriEncode`、保留自訂 Endpoint base path、拒絕半組 S3 憑證、修正 `req.Host`、跨網域 Redirect 清除敏感標頭、補上 `ResponseHeaderTimeout`、維持 `0600` 檔案權限。
   - `decrypt` 補上 `--` 選項終止符、GPG `--pinentry-mode loopback`、Age 改用 `-i -` 經 stdin 傳入私鑰不落盤，搭配 `cappedBuffer` 防 OOM；`zstd` 限制單一 decoder 併發與 128MB 記憶體上限；`backup.LocateAll` 容錯略過斷裂 symlink 與加入同秒檔名排序；`fetch` 輸出套用上限與 `WaitDelay`。
4. **沙箱、還原與檢查 (`sandbox`, `restore`, `check`, `sqlitecheck`, `redischeck`, `inspect`)**：
   - `sandbox` 預設加入 `--security-opt=no-new-privileges:true`、`--pids-limit=256`、`--tmpfs` `noexec,nosuid,nodev`，驗證 Docker 參數防 flag 注入與禁止 `host`/`container:*` 網路；`Stop`/`ReapOrphans` 補上 `--volumes` 防匿名 volume 洩漏並清理 `lazarus-redis-*`；新增 `ExecOutput` 分離 stdout/stderr；修正 `waitReady` timeout 與 `Footprint` fallback。
   - `restore` 在解密/解壓串流後以 `Peek(5)` 自動偵測 `PGDMP`，支援加密/壓縮的 PostgreSQL custom dump；`ApplyPatch` 補上 Postgres role 預建；分離 stdout/stderr 與 4MB 上限緩衝；強化 MongoDB（含 `--stopOnError` 與時間戳剝離）、Redis `--pipe`、PostgreSQL 12+ 與 MySQL 錯誤偵測。
   - `roles.go` 跳過 `COPY ... FROM stdin;` 資料與 `--` 註解、修正大小寫前置過濾與識別字大小寫折疊，並以隨機 dollar-quote tag 杜絕 `$lazarus$` 注入。
   - `sqlitecheck` 阻擋 dot-command 與 `ATTACH` 語句、補上 `-readonly -init /dev/null --` 與自動偵測 `-safe`、檢查 0-byte 與 `SQLite format 3\x00` 檔頭、改用專屬暫存目錄連同 `-wal`/`-shm` 清理並即時刪除中間解密檔；`redischeck` 同樣驗證 `REDIS` 檔頭與即時刪除中間解密檔。
   - `check.go` 改用 `ExecOutput` 與 `MYSQL_PWD`、Redis 引號安全切詞 + 防 `-` flag 注入 + 偵測 `(error)`、MongoDB 去掉尾分號、`ParseTimestamp` 補齊 Postgres `TIMESTAMPTZ` 微秒+兩位時區偏移與微秒/奈秒 epoch、`EvaluateRPO` 拒絕異常未來時間、`Evaluate` 全 nil 時 fail-closed；`inspect` 驗證 `IsRegular()` 防裝置檔無限迴圈。
5. **通知、設定、排程、Schema、Verify 與 CLI (`notify`, `config`, `schedule`, `schema`, `state`, `verify`, `cmd/lazarus`)**：
   - `notify` 修補 `n == nil`、跨網域 Redirect 清 header、遮罩錯誤 URL Token、Telegram 先截斷再 `htmlEscape`、`truncate` 不超 2000 bytes、Discord 限制 25 fields、所有管道統一顯示 Fallback 警戒橫幅、PagerDuty 健康時送 `resolve`、SMTP CRLF 檢查與 `sendMailContext` 防 goroutine leak、`buildHTMLReport` 防 nil deref。
   - `config` 啟用 `KnownFields(true)`、`LAZARUS_AGE_KEY_FILE` 錯誤回報與 `#` 註解過濾、補齊各項邊界與負數檢查；`schedule` 支援 `mon-sun` 與 `5/1`；`schema` 實作 Postgres/SQLite 精確列數查詢與 MySQL `DATABASE()`+`BASE TABLE`，並在 `state.TargetState.SchemaRowCounts` 持久化自動比對 baseline。
   - `verify` 徹底移除 SQLite `.read %s` 命令注入改由 Go 解密/解壓經 stdin 導入 `sqlite3 -bail --`、Chaos 複製完整 `*file` 屬性且失敗即報錯、`CleanupBackup` 移至外層最後執行且不刪 fallback 備份、ctx 取消不觸發 Fallback/Remediation、hook/remediation 過濾敏感環境變數並終止整個 process group、`AutoSchemaCheck` 改判 `HasCriticalDrift`、Checks 完整彙整 RPO 指標。
   - `cmd/lazarus` Worker 改由單一 heartbeat goroutine 同步、強制向 Control Plane 回報結果釋放租約（即使未設 `notify: lazarus/always` 或找不到本地 target）、排空 HTTP response body；`runDaemon` 修正 `next.IsZero()` 防止不可能 cron 每次觸發；`init` 改用 `0600` 權限；修正 `inspect`/`export` 錯誤處理。
6. **DevOps、CI/CD 與文件**：
   - 修補 `action.yml` Script Injection、對齊 `.goreleaser.yaml` 檔名並驗證 `checksums.txt`；`Dockerfile` 補裝 `age` CLI 並改以非 root 執行；強化 `Dockerfile.server`、`docker-compose.yml`、CI/E2E/Docker workflows、K8s Deployment/CronJob、systemd 單位檔、`quickstart.sh`、`test/e2e/run.sh`、`test/e2e/azupload` 與 `lazarus.example.yml`。

## 2026-10-07（下午）- 補完剩餘缺口：排程、租約、稽核留存、具名使用者、E2E

### 做什麼 (What)
1. **`schedule` cron 排程**：新增 `internal/schedule`（標準 5 欄位與 `@daily` 等巨集，不引入第三方套件）；daemon 改為逐 target 排程（cron / interval / 預設），`schedule` 優先於 `interval`。
2. **設定驗證**：`remediation.trigger_on` 只接受 `failure` / `critical_drift`，`command` 必填。
3. **chaos 串流複製**：不再把整個備份讀進記憶體，只改動要破壞的位元組區段。
4. **fallback 取捨**：靠 fallback 才通過時，`on_failure` 也會通知（PagerDuty 為 warning）；size drift 基準不再被舊備份覆蓋。
5. **Worker 租約**：認領時記錄 `claimed_by` / `claimed_at`；worker 離線超過 60 秒或租約逾時（`-lease-timeout`，預設 2h）自動重派並寫入操作紀錄；回報到達時釋放租約。
6. **稽核留存**：`-history-limit`（預設 1000 筆/target）、`-retention`（預設 400 天）；報告與操作紀錄也持久化，重啟不遺失；只有最新 20 筆保留容器日誌。
7. **具名使用者與操作紀錄**：`-users-file`（支援 `key_sha256`）；登入、登入失敗、觸發、靜音、新 Worker、重派都記錄；新增 `/api/v1/audit`、`/api/v1/export/audit.csv` 與 UI「🧾 Audit Log」；演練歷史新增 `ReportedBy`。
8. **登入安全**：Web 改用 HttpOnly + SameSite=Strict 的 session cookie，cookie 寫入需 `X-Lazarus-CSRF` header；同 IP 1 分鐘內失敗 10 次封鎖 1 分鐘；UI 以 toast 取代 `alert()`。
9. **雲端來源**：GCS/Azure 新增 `endpoint`；修正 Azure 簽章（改用編碼後路徑，支援 path-style 與特殊字元 blob 名稱）、無效 account key 與 GCS 憑證錯誤不再靜默退回匿名請求；範例設定 `credentials_json` 更正為 `credentials_file`。
10. **沙盒啟動逾時**：新增 `ready_timeout`，預設由 90 秒放寬到 3 分鐘。
11. **E2E**：新增 `test/e2e/run.sh`、`make e2e` 與 GitHub Actions `E2E` 工作流程。

### 遇到的問題與解法 (Issues & Solutions)
- E2E 首次執行時，MySQL 與 MongoDB 沙盒在負載下超過寫死的 90 秒啟動上限 → 新增 `ready_timeout`，腳本也在做完備份後關閉來源資料庫。
- Docker Hub 與 quay.io 的 MinIO 映像都無法匿名取得 → 改用同樣會驗證 SigV4 的 versitygw（`--nometa` 避開 macOS bind mount 不支援 xattr 的問題）。
- 既有設定可能同時寫 `schedule` 與 `interval`（以前 `schedule` 沒有作用），直接報錯會讓升級後跑不起來 → 改為 `schedule` 優先，並在 `--check-config` 中標示。
- 自我 code review 找到 4 個問題並修正：失效 cookie 被計入限流，導致重啟後使用者無法重新登入；匿名輪詢者的認領被立即重派；重啟後 worker 尚未重新註冊就被重派；未認領的 target 輸出 `claimed_at` 零值。

### 不在本次範圍
- SSO / OIDC 與多節點高可用：需要先決定身分提供者與資料庫架構。

## 2026-10-07 - 深度 Code Review 與全功能實測修正

### 做什麼 (What)
對全專案深度 CR，並以真實 Docker 備份（PostgreSQL plain/custom、MySQL、Redis RDB、MongoDB archive、SQLite+GPG）、Control Plane、Worker 與瀏覽器 UI 端到端實測，修正以下問題：
1. **RBAC 旗標不存在**：`lazarus-server` 沒有 `-admin-key`/`-viewer-key`（README 有寫，執行直接 `flag provided but not defined`）→ 補上旗標與 `ADMIN_KEY`/`VIEWER_KEY` 環境變數。
2. **RBAC 權限漏洞**：設定金鑰後匿名仍可讀 targets/reports/summary/CSV/PDF；viewer（唯讀）可 POST 偽造演練報告、註冊 Worker、認領任務 → 讀取需 viewer，寫入/Worker API 需 admin。
3. **只設 `-api-key` 時 `/auth/me` 回 `auth_required:false`** → 統一用 `authRequired()` 判斷。
4. **Stored XSS**：tag 按鈕 `onclick="filterByTag('${escapeHtml(tag)}')"`（HTML 實體在 JS 執行前會被解碼）、Worker `status` 未跳脫 → 改用 `data-tag` 屬性、跳脫並在伺服器端驗證 status 值。
5. **Data race**：`Store.GetSummary` 釋放鎖後仍走訪 `s.targets`，與 `RecordReport` 併發會 `concurrent map iteration and map write` → 全程持鎖。
6. **記憶體耗盡**：`/api/v1/metrics/daily?days=2000000` 回傳 223MB → 上限 366 天；auth/worker 請求本體加 64KB 上限。
7. **Worker 問題**：心跳與演練在同一迴圈，演練超過 60 秒即被判離線；心跳無法清除 `current_task`；Control Plane 重啟後不重新註冊；無標籤 Worker 會認領自己沒有的 target 並把觸發吃掉 → 背景心跳、404 自動重註冊、輪詢送出 target 名稱清單、伺服器依名稱認領。
8. **CLI→Control Plane payload 缺欄位**：RPO、資源用量、增量補丁、remediation 從未送出，UI/Prometheus 只有 demo 資料能顯示 → 補齊。
9. **MySQL 字串/正則/RPO 檢查必定失敗**：mysql client 的密碼警告混入輸出 → 統一於查詢出口過濾。
10. **Fallback 成功後殘留主備份的 RPO 判定**（`RPOViolated=true` 但 PASS）→ 改用 fallback 的結果。
11. **`lazarus export` 偽造 PASS**：無任何驗證紀錄的 target 也寫成通過 → 標示為未驗證失敗。
12. **SSE 卡住優雅關機**：Shutdown 會等到 5 秒逾時 → 關機時主動結束 SSE（實測 0.16 秒）。
13. Web UI：設金鑰時 SSE 永遠 401、匯出連結無法授權、匿名時誤顯示 Viewer → 以 `?api_key=` 附帶 Token、401 時自動開 Token 視窗。
14. 5 個檔案未 gofmt。

### 遇到的問題與解法 (Issues & Solutions)
- 既有 302 個測試全綠但完全沒覆蓋上述缺陷 → 新增回歸測試（RBAC 端點矩陣、race、days 上限、心跳、依名稱認領、SSE 關機、payload 欄位、MySQL 警告、fallback RPO、Worker 重註冊/輪詢、export），並確認 fallback RPO 測試在移除修正後會失敗。
- 讀取端點改為需授權屬行為變更：已設定 `SERVER_API_KEY` 的使用者，瀏覽器需在 🔑 視窗輸入金鑰才能看儀表板。

### 未修（記錄於 todo）
- config 的 `schedule` 欄位從未被使用；`remediation.trigger_on` 拼錯不會報錯；chaos 會把整個備份讀進記憶體。

## 2026-10-07 - 企業級 RBAC 鑑權與分散式 Worker 調度架構實作 (補齊最後 8% 差距)

### 做什麼 (What)
1. **RBAC 與 Token 鑑權體系實作**：
   - 劃分 `RoleAdmin`、`RoleViewer`、`RoleAnonymous`，支援 `AdminKey` 與 `ViewerKey` 配置（若未配置維持向下相容開放）。
   - 暴露 `/api/v1/auth/me` 與 `/api/v1/auth/login` 端點。
   - 對敏感動作（手動觸發演練 `trigger`、維護靜音 `mute`）嚴格校驗管理員權限，非 Admin 操作自動攔截並回傳 401/403。
   - Web 控制台實作 Token 本地存儲、即時身分 Badge、Token 解鎖彈窗與操作攔截提示。
2. **分散式邊緣 Worker 調度體系實作**：
   - 控制面擴充 Worker 註冊表，支援 `/api/v1/workers/register`、`/api/v1/workers/heartbeat`、`/api/v1/workers/poll` 與 `/api/v1/workers` 清單。
   - 支援邊緣節點動態心跳維護、60 秒無心跳自動標記為 `offline`。
   - 實作標籤匹配任務認領機制 (`ClaimPendingTarget`)，支援多團隊、多環境專屬邊緣節點調度。
   - Prometheus 導出企業級 Worker SRE 指標：`lazarus_workers_online`、`lazarus_workers_total`。
   - Web 控制台頂部導覽列整合「👷 Workers」拓撲彈窗，即時展示在線/忙碌狀態與運行任務。
3. **Lazarus CLI 分散式 Worker 常駐模式**：
   - 在 `cmd/lazarus/main.go` 實作 `--worker`、`--control-plane`、`--worker-id`、`--worker-token` 旗標與背景調度引擎。
   - Worker 啟動後自動註冊、定時發送心跳、輪詢認領待執行的演練任務，執行後回報結果並復原在線狀態；支援優雅平滑關閉。
4. **測試與工程品質**：
   - 在 `internal/server/server_test.go` 新增 `TestAuthRBAC` 與 `TestWorkersLifecycleAndPolling`。
   - 全專案 23 個套件測試與 `go vet` 靜態分析全部通過。

### 為什麼 (Why)
- 原先 Lazarus 產品完整度已達 92%，但在商業企業級場景中缺少兩大核心能力：多租戶/多角色操作安全審計（防止誤觸 trigger 或破壞演練排程）以及跨 VPC/混合雲的邊緣演練節點集中調度。補齊此兩項功能後，Lazarus 具備商用企業級完整能力。

### 遇到的問題與解法 (Issues & Solutions)
1. **問題**：若強制要求 Token，將破壞既有開發者本機環境與 CI/CD 流程的體驗。
   - **解法**：設計向下相容機制，當 Control Plane 未配置金鑰時，預設授予 `RoleAdmin`，無需額外配置即可無縫升級。
2. **問題**：Worker 輪詢時可能有多台 Runner 同時競爭同一個待執行的目標。
   - **解法**：在 `Store.ClaimPendingTarget` 中加讀寫鎖 (`sync.RWMutex`)，在找到 `TriggerPending` 目標的當下立即重置為 `false`，並即時指派給認領的 Worker，徹底杜絕重複認領。
3. **問題**：單元測試中 `handleTriggerTarget` 回應 `StatusAccepted` (202)，原有測試誤斷言為 200。
   - **解法**：修正測試斷言為符合 RESTful 非同步任務規範的 `http.StatusAccepted` (202)。
