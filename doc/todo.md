# 待辦與進度清單 (TODO)

## 企業級分散式災難復原平台強化 (100% Milestone)
- [x] 資料模型層：在 `internal/server/models.go` 定義 `UserRole`、`AuthStatusResponse`、`WorkerStatus`、`WorkerRecord`、`WorkerPollResponse`
- [x] 存儲層：在 `internal/server/store.go` 擴充 `workers` 映射表、實作 `RegisterWorker`、`HeartbeatWorker`、`GetWorkers`、`ClaimPendingTarget`
- [x] 控制面伺服器：在 `internal/server/server.go` 擴充 `AdminKey` 與 `ViewerKey`、實作 RBAC 權限中介層、註冊 Auth 與 Worker 相關 API 路由
- [x] Prometheus 指標：在 `internal/server/metrics.go` 暴露 `lazarus_workers_online` 與 `lazarus_workers_total`
- [x] Web 控制台 UI：在 `internal/server/index.html` 加入「👷 Workers」與「🔑 Admin/Viewer」面板、實作 `authFetch`、Token 本地存儲、即時狀態渲染與權限攔截
- [x] CLI 分散式 Worker 模式：在 `cmd/lazarus/main.go` 實作 `--worker` 模式、註冊心跳與輪詢認領待執行的演練任務
- [x] 單元測試：在 `internal/server/server_test.go` 新增 `TestAuthRBAC` 與 `TestWorkersLifecycleAndPolling` 完整涵蓋
- [x] 驗證：全專案 23 個套件測試 (`go test -count=1 ./...`) 與靜態分析 (`go vet ./...`) 100% 通過
- [x] 文檔：更新 `README.md`、`lazarus.example.yml` 與 `doc/` 文件索引

## 深度 CR 修正 (2026-10-07)
- [x] `lazarus-server` 補上 `-admin-key` / `-viewer-key` 旗標
- [x] RBAC：讀取需 viewer；回報/Worker/觸發/靜音需 admin；`auth_required` 涵蓋舊版 `api-key`
- [x] 修 Web UI stored XSS（tag onclick、worker status）
- [x] 修 `Store.GetSummary` data race
- [x] `metrics/daily` days 上限與小型請求本體上限
- [x] Worker：背景心跳、重新註冊、依 target 名稱認領、清除 current_task
- [x] CLI→Control Plane payload 補齊 RPO / 資源 / 補丁 / remediation 欄位
- [x] MySQL 字串/正則/RPO 檢查過濾密碼警告
- [x] Fallback 成功時使用 fallback 的 RPO 判定
- [x] `lazarus export` 不再把未驗證 target 標為 PASS
- [x] SSE 不再阻塞優雅關機；UI SSE/匯出帶 Token
- [x] config `schedule` 欄位實作 cron 排程或移除
- [x] 驗證 `remediation.trigger_on` 只能是 `failure` / `critical_drift`
- [x] chaos 改為串流複製，避免大型備份整檔載入記憶體
- [x] UI 對 403 改用非阻塞提示取代 `alert()`

## 剩餘缺口補完 (2026-10-07 下午)
- [x] fallback 成功仍通知；size drift 基準不被舊備份覆蓋
- [x] Worker 任務租約與重派（離線／逾時）
- [x] 稽核紀錄留存（筆數＋天數）與重啟後持久化
- [x] 具名使用者（users file）與操作紀錄 API／CSV／UI
- [x] session cookie 登入、CSRF header、驗證失敗限流
- [x] GCS / Azure `endpoint`、Azure 簽章修正、憑證錯誤不再靜默
- [x] 沙盒 `ready_timeout`
- [x] E2E 腳本與 CI 工作流程（6 種資料庫、GPG/age、S3/GCS/Azure 模擬器、RBAC、Worker 租約）
- [ ] SSO / OIDC 整合（待決定身分提供者）
- [ ] 多節點高可用（待決定資料庫，例如 PostgreSQL）

## 全專案深度 CR 修正 (2026-12-24)
- [x] Control Plane：修補 `/api/v1/auth/me` 限流繞過、Store 深拷貝消除 `GetTargets`/`pruneHistory` Data Race、`handleExportPDF` 套用 tag scoped summary、移除 GET poll 寫入副作用與修復 `targets` 參數解析、Prometheus `promQuote` 合規跳脫與選用 `-protect-metrics`、`-tls-cert`/`-tls-key`、狀態檔 `0600`+`fsync`+損毀備份、sessionStore 上限與安全 HTTP headers
- [x] Web UI：修復 `computeScopedSummary` tag 篩選統計歸零、`#exportPDFBtn` 同步 `?tag=`、未登入輪詢不清空輸入中的 API Key
- [x] 報表與終端 UI：修正 `certpdf` 絕對定位 `Tm` 與編碼/超頁提示、修補 `report/html.go` Stored XSS、修正 `report.Text` fallback nil deref 與 Markdown/HTML 注入、修正 `ui.Tracker` 游標 off-by-one 與併發/double-stop panic
- [x] 雲端存取、解壓與加解密：`gcsfetch` 依憑證分鍵 `tokenCache` 與 JWT `json.Marshal`/`token_uri` 白名單、`s3fetch`/`azurefetch` URL 轉義與 Host/路徑驗證、跨網域 Redirect 清敏感 Header、維持 `0600` 下載權限、`zstd` 記憶體與併發上限、`decrypt` 補 `--`/GPG `loopback`/Age stdin 傳鑰不落盤
- [x] 沙箱、還原與檢查：預設 `no-new-privileges`/`pids-limit`、Docker `--volumes` 清理、`restore` 解密/解壓後 `Peek(5)` 偵測 `PGDMP`、強化 Mongo/Redis/Postgres/MySQL 錯誤偵測與分離 stderr、`roles.go` 跳過 `COPY` 區塊與隨機 dollar-quote tag、SQLite 禁 dot-command/`ATTACH` + `-readonly`/`-safe` + 0-byte 檔頭檢查、Redis RDB 0-byte 檔頭檢查與清理、`check.go` RPO `TIMESTAMPTZ`/微秒奈秒 epoch 與未來時間防呆、`inspect` 檢查 `IsRegular()`
- [x] 通知、設定、排程、Schema、Verify 與 CLI：`notify` 平台長度/跳脫/Fallback 橫幅/SMTP CRLF 與 timeout、`config` 啟用 `KnownFields` 與邊界檢查、`schedule` 支援 `mon-sun` 與 `5/1`、`schema` 精確列數查詢與持久化 baseline、`verify` SQLite patch 改 stdin 導入/Chaos 複製完整屬性/`CleanupBackup` 順序/hook 過濾敏感環境變數與 process group kill、Worker 強制上報與單一 heartbeat goroutine、`runDaemon` 檢查 `next.IsZero()`
- [x] DevOps、CI/CD 與文件：修補 `action.yml` Script Injection 與 Release 下載驗章、`Dockerfile` 補裝 `age` 與非 root、強化 `docker-compose.yml`/K8s/systemd/E2E 腳本、同步 `doc/plan.md`、`doc/worklog.md` 與 `doc/todo.md`

## 全專案 CR 修正 (2026-12-24)
- [x] RPO 時區、export 最近結果、fallback 降級狀態、未來時間戳記
- [x] cron 日光節約時間、狀態檔保護、稽核紀錄上限、Worker 清除
- [x] 回收器擁有者判斷、Redis 暫存明文、容器撞名
- [x] MySQL utf8mb4、SQLite WAL、損壞 RDB、`pg_` schema 篩選、時區資料、Compose `/tmp`
- [x] 增量補丁過濾與排序、Chaos 判定、PagerDuty 事件、雲端備份時間
- [x] 儀表板 CSS 內嵌與 CSP、專案連結、README 設定名稱
- [x] 每項補上回歸測試或以 Docker 實測

## 壞備份誤判與顯示修正 (2026-12-24)
- [x] 截斷的 dump、空備份、沒有 checks 的提醒
- [x] `database` 設定與自動選用、DEFINER 帳號、pg_dumpall 角色
- [x] 文字檢查的顯示與個資遮蔽
- [x] E2E 加入截斷、空備份、`--databases`、DEFINER 案例
- [ ] 用真實的 MariaDB 備份驗證
- [ ] 開瀏覽器確認 Control Plane 的檢查結果文字
