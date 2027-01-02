-- PandaNexus 中枢 SQLite schema（与 docs/tech/architecture.md §4、br-05 §10 对齐）
-- 状态机：待识别 → 已识别 → 已整理 → 已刮削 → 已入库 →(可播)
--         已入库 → 降级(link_invalid) / 失效(resource_deleted)

CREATE TABLE IF NOT EXISTS media_item (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    kind          TEXT    NOT NULL DEFAULT '',          -- movie | series | episode
    title         TEXT    NOT NULL DEFAULT '',
    year          INTEGER NOT NULL DEFAULT 0,
    tmdb_id       INTEGER NOT NULL DEFAULT 0,
    p115_file_id  TEXT    NOT NULL DEFAULT '',
    p115_pickcode TEXT    NOT NULL DEFAULT '',          -- 115 取直链的标识（实测 M-2：downurl 需要 pickcode 而非 file_id）
    p115_path     TEXT    NOT NULL DEFAULT '',
    strm_rel_path TEXT    NOT NULL DEFAULT '',
    category      TEXT    NOT NULL DEFAULT '',
    state         TEXT    NOT NULL DEFAULT '待识别',
    failure_kind  TEXT    NOT NULL DEFAULT '',
    created_at    TEXT    NOT NULL,
    updated_at    TEXT    NOT NULL
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_media_item_strm_rel_path
    ON media_item(strm_rel_path) WHERE strm_rel_path <> '';
CREATE UNIQUE INDEX IF NOT EXISTS idx_media_item_p115_file_id
    ON media_item(p115_file_id) WHERE p115_file_id <> '';

CREATE TABLE IF NOT EXISTS strm_link (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    media_item_id INTEGER NOT NULL REFERENCES media_item(id) ON DELETE CASCADE,
    file_id       TEXT    NOT NULL DEFAULT '',
    pickcode      TEXT    NOT NULL DEFAULT '',       -- 115 pickcode（302 换链端点的定位键）
    mode          TEXT    NOT NULL DEFAULT 'redirect', -- redirect=写中枢 302 换链地址；direct=已按播放器 UA 回写直链
    player_ua     TEXT    NOT NULL DEFAULT '',       -- 回写直链时使用的播放器 UA（续期必须用同一 UA 重签）
    player_ua_hits INTEGER NOT NULL DEFAULT 0,       -- 同一 UA 连续命中次数（≥2 才回写直链）
    multi_ua      INTEGER NOT NULL DEFAULT 0,        -- 1 = 观测到多个播放器 UA，禁止回写直链（只允许 302 换链）
    url           TEXT    NOT NULL,                  -- 视同凭据（BR-R5），导出时脱敏
    url_hash      TEXT    NOT NULL,
    issued_at     TEXT    NOT NULL,
    expires_at    TEXT    NOT NULL DEFAULT '',       -- 空 = 未知/不过期（M-6 结果回填）
    renewed_at    TEXT    NOT NULL DEFAULT '',
    last_check_at TEXT    NOT NULL DEFAULT '',
    check_result  TEXT    NOT NULL DEFAULT '',       -- ok | link_invalid | resource_deleted | unknown
    failure_kind  TEXT    NOT NULL DEFAULT '',
    raw_error     TEXT    NOT NULL DEFAULT '',
    created_at    TEXT    NOT NULL,
    updated_at    TEXT    NOT NULL
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_strm_link_media_item
    ON strm_link(media_item_id);

CREATE TABLE IF NOT EXISTS library_index_task (
    id               INTEGER PRIMARY KEY AUTOINCREMENT,
    media_item_id    INTEGER NOT NULL REFERENCES media_item(id) ON DELETE CASCADE,
    organize_task_id INTEGER NOT NULL DEFAULT 0,
    idem_key         TEXT    NOT NULL,
    state            TEXT    NOT NULL DEFAULT 'pending', -- pending|running|done|failed
    error            TEXT    NOT NULL DEFAULT '',
    elapsed_ms       INTEGER NOT NULL DEFAULT 0,
    created_at       TEXT    NOT NULL,
    updated_at       TEXT    NOT NULL
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_library_index_task_idem
    ON library_index_task(idem_key);

-- ===== P3 新增（BR-3 整理 / BR-4 刮削）=====

CREATE TABLE IF NOT EXISTS organize_task (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    media_item_id INTEGER NOT NULL DEFAULT 0,
    src_path      TEXT    NOT NULL,
    target_path   TEXT    NOT NULL DEFAULT '',
    state         TEXT    NOT NULL DEFAULT 'pending', -- pending|parsing|matching|moving|done|unmatched|failed
    reason        TEXT    NOT NULL DEFAULT '',
    tmdb_id       INTEGER NOT NULL DEFAULT 0,
    elapsed_ms    INTEGER NOT NULL DEFAULT 0,
    created_at    TEXT    NOT NULL,
    updated_at    TEXT    NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_organize_task_src ON organize_task(src_path);
CREATE INDEX IF NOT EXISTS idx_organize_task_media_item ON organize_task(media_item_id);

-- BR-3 §6 分类规则表（条件 → 目标二级目录，可配置；seq 为匹配顺序）。
CREATE TABLE IF NOT EXISTS organize_rule (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    seq         INTEGER NOT NULL DEFAULT 0,
    name        TEXT    NOT NULL DEFAULT '',
    when_json   TEXT    NOT NULL DEFAULT '{}',
    target      TEXT    NOT NULL,
    enabled     INTEGER NOT NULL DEFAULT 1,
    created_at  TEXT    NOT NULL,
    updated_at  TEXT    NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_organize_rule_seq ON organize_rule(seq, id);

CREATE TABLE IF NOT EXISTS unmatched_item (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    media_item_id INTEGER NOT NULL DEFAULT 0,
    src_path      TEXT    NOT NULL,
    file_name     TEXT    NOT NULL DEFAULT '',
    parsed_json   TEXT    NOT NULL DEFAULT '',
    reason        TEXT    NOT NULL DEFAULT '',
    state         TEXT    NOT NULL DEFAULT 'open', -- open | resolved
    resolved_at   TEXT    NOT NULL DEFAULT '',
    created_at    TEXT    NOT NULL
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_unmatched_item_src ON unmatched_item(src_path);

CREATE TABLE IF NOT EXISTS metadata_task (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    media_item_id INTEGER NOT NULL DEFAULT 0,
    tmdb_id       INTEGER NOT NULL DEFAULT 0,
    kind          TEXT    NOT NULL DEFAULT '',
    lang          TEXT    NOT NULL DEFAULT '',
    state         TEXT    NOT NULL DEFAULT 'pending', -- pending|done|missing|failed|suspended_network
    reason        TEXT    NOT NULL DEFAULT '',
    elapsed_ms    INTEGER NOT NULL DEFAULT 0,
    created_at    TEXT    NOT NULL,
    updated_at    TEXT    NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_metadata_task_item ON metadata_task(media_item_id);

CREATE TABLE IF NOT EXISTS metadata_locked_field (
    id             INTEGER PRIMARY KEY AUTOINCREMENT,
    media_item_id  INTEGER NOT NULL,
    field          TEXT    NOT NULL,
    value          TEXT    NOT NULL,
    source         TEXT    NOT NULL DEFAULT 'manual',
    original_value TEXT    NOT NULL DEFAULT '',
    locked_at      TEXT    NOT NULL,
    created_at     TEXT    NOT NULL,
    updated_at     TEXT    NOT NULL
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_locked_field_item ON metadata_locked_field(media_item_id, field);

CREATE TABLE IF NOT EXISTS metadata_missing (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    media_item_id INTEGER NOT NULL,
    kind          TEXT    NOT NULL DEFAULT '',   -- 缺失类型：not_found(TMDB 未命中) | fetch_error(取数失败) | write_error(落盘失败) | unknown(兜底)
    reason        TEXT    NOT NULL DEFAULT '',
    created_at    TEXT    NOT NULL
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_missing_item_reason ON metadata_missing(media_item_id, reason);

CREATE TABLE IF NOT EXISTS scrape_stat (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    media_item_id INTEGER NOT NULL,
    source        TEXT    NOT NULL DEFAULT 'tmdb',
    endpoint      TEXT    NOT NULL DEFAULT '',
    lang          TEXT    NOT NULL DEFAULT '',
    hit           INTEGER NOT NULL DEFAULT 0,
    elapsed_ms    INTEGER NOT NULL DEFAULT 0,
    created_at    TEXT    NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_scrape_stat_item ON scrape_stat(media_item_id);

-- ===== BR-1 资源发现 =====
CREATE TABLE IF NOT EXISTS source (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    name          TEXT    NOT NULL,
    kind          TEXT    NOT NULL DEFAULT '',    -- tg-channel | site
    priority      INTEGER NOT NULL DEFAULT 0,
    tags          TEXT    NOT NULL DEFAULT '',
    enabled       INTEGER NOT NULL DEFAULT 1,
    status        TEXT    NOT NULL DEFAULT 'ok',  -- ok | degraded | failed
    fail_count    INTEGER NOT NULL DEFAULT 0,
    empty_streak  INTEGER NOT NULL DEFAULT 0,
    last_ok_at    TEXT    NOT NULL DEFAULT '',
    last_error    TEXT    NOT NULL DEFAULT '',
    backoff_until TEXT    NOT NULL DEFAULT '',
    created_at    TEXT    NOT NULL,
    updated_at    TEXT    NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_source_name ON source(name);

CREATE TABLE IF NOT EXISTS search_request (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    keyword      TEXT    NOT NULL,
    keyword_norm TEXT    NOT NULL,
    type         TEXT    NOT NULL DEFAULT '',
    year         TEXT    NOT NULL DEFAULT '',
    started_at   TEXT    NOT NULL,
    elapsed_ms   INTEGER NOT NULL DEFAULT 0,
    hit_sources  INTEGER NOT NULL DEFAULT 0,
    source_count INTEGER NOT NULL DEFAULT 0,
    total_results INTEGER NOT NULL DEFAULT 0,
    invalid_count INTEGER NOT NULL DEFAULT 0,
    cached       INTEGER NOT NULL DEFAULT 0,
    detail_json  TEXT    NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_search_request_norm ON search_request(keyword_norm, started_at);

CREATE TABLE IF NOT EXISTS search_result (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    request_id   INTEGER NOT NULL,
    source       TEXT    NOT NULL,
    title        TEXT    NOT NULL,
    share_url    TEXT    NOT NULL,
    pan_type     TEXT    NOT NULL DEFAULT '',
    quality      TEXT    NOT NULL DEFAULT '',
    extract_code TEXT    NOT NULL DEFAULT '',
    info_hash    TEXT    NOT NULL DEFAULT '',
    size         TEXT    NOT NULL DEFAULT '',
    landing      TEXT    NOT NULL DEFAULT '',
    in_library   INTEGER NOT NULL DEFAULT 0,
    in_library_level TEXT NOT NULL DEFAULT '',
    published_at TEXT    NOT NULL DEFAULT '',
    created_at   TEXT    NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_search_result_req ON search_result(request_id);

CREATE TABLE IF NOT EXISTS upstream_notice (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    repo         TEXT    NOT NULL DEFAULT '',
    sha          TEXT    NOT NULL DEFAULT '',
    kind         TEXT    NOT NULL DEFAULT '',  -- added | removed | fixed | other
    plugin       TEXT    NOT NULL DEFAULT '',
    title        TEXT    NOT NULL DEFAULT '',
    seen_at      TEXT    NOT NULL DEFAULT '',
    -- BR-1 §8 采纳：把提示中的新来源以适配器形式并入来源清单（不改写 config.yaml）。
    adopted      INTEGER NOT NULL DEFAULT 0,
    adopted_name TEXT    NOT NULL DEFAULT '',
    adopted_kind TEXT    NOT NULL DEFAULT '',
    adopted_url  TEXT    NOT NULL DEFAULT '',
    adopted_at   TEXT    NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_upstream_notice_sha_plugin ON upstream_notice(sha, plugin);

-- ===== BR-2 转存与跨盘复制 =====
CREATE TABLE IF NOT EXISTS credential (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    name            TEXT    NOT NULL,
    ciphertext      TEXT    NOT NULL,
    nonce           TEXT    NOT NULL DEFAULT '',
    status          TEXT    NOT NULL DEFAULT 'ok',  -- ok | auth_invalid | rate_limited
    last_checked_at TEXT    NOT NULL DEFAULT '',
    updated_at      TEXT    NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_credential_name ON credential(name);

-- 账号级风控冷却（BR-2 §6 / 115 风控实测约束）：level 为升级档位（1→60s 2→5m 3→15m 4→30m），
-- until_at 为可再次发起请求的时间（RFC3339Nano UTC）。持久化，进程重启不清零。
CREATE TABLE IF NOT EXISTS account_cooldown (
    name       TEXT    NOT NULL PRIMARY KEY,
    level      INTEGER NOT NULL DEFAULT 0,
    until_at   TEXT    NOT NULL DEFAULT '',
    updated_at TEXT    NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS transfer_task (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    idem_key      TEXT    NOT NULL,
    kind          TEXT    NOT NULL DEFAULT 'share',  -- share | crosspan
    state         TEXT    NOT NULL DEFAULT 'pending',
    share_url     TEXT    NOT NULL DEFAULT '',
    target_dir    TEXT    NOT NULL DEFAULT '',
    failure_reason TEXT   NOT NULL DEFAULT '',
    raw_error     TEXT    NOT NULL DEFAULT '',
    elapsed_ms    INTEGER NOT NULL DEFAULT 0,
    attempts      INTEGER NOT NULL DEFAULT 0,
    created_at    TEXT    NOT NULL,
    updated_at    TEXT    NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_transfer_task_idem ON transfer_task(idem_key);
CREATE INDEX IF NOT EXISTS idx_transfer_task_state ON transfer_task(state);

CREATE TABLE IF NOT EXISTS transfer_subtask (
    id             INTEGER PRIMARY KEY AUTOINCREMENT,
    task_id        INTEGER NOT NULL,
    file_path      TEXT    NOT NULL DEFAULT '',
    size           INTEGER NOT NULL DEFAULT 0,
    uploaded_parts INTEGER NOT NULL DEFAULT 0,
    total_parts    INTEGER NOT NULL DEFAULT 0,
    state          TEXT    NOT NULL DEFAULT 'pending', -- pending|done|failed|skipped
    reason         TEXT    NOT NULL DEFAULT '',
    created_at     TEXT    NOT NULL,
    updated_at     TEXT    NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_transfer_subtask_task ON transfer_subtask(task_id);

CREATE TABLE IF NOT EXISTS transfer_record (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    idem_key   TEXT    NOT NULL,
    task_id    INTEGER NOT NULL DEFAULT 0,
    result     TEXT    NOT NULL DEFAULT '',
    created_at TEXT    NOT NULL,
    updated_at TEXT    NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_transfer_record_idem ON transfer_record(idem_key);

-- ===== BR-7 健康与告警 =====
CREATE TABLE IF NOT EXISTS probe_record (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    round_id   TEXT    NOT NULL DEFAULT '',
    target     TEXT    NOT NULL,
    kind       TEXT    NOT NULL DEFAULT 'liveness', -- liveness | function | deep
    result     TEXT    NOT NULL,                    -- ok | fail | no_signal
    elapsed_ms INTEGER NOT NULL DEFAULT 0,
    detail     TEXT    NOT NULL DEFAULT '',
    raw        TEXT    NOT NULL DEFAULT '',
    created_at TEXT    NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_probe_record_target_time ON probe_record(target, created_at);

CREATE TABLE IF NOT EXISTS alert_state (
    id               INTEGER PRIMARY KEY AUTOINCREMENT,
    dedupe_key       TEXT    NOT NULL,
    level            TEXT    NOT NULL DEFAULT 'warning', -- critical | warning | info
    state            TEXT    NOT NULL DEFAULT 'open',    -- open | resolved
    title            TEXT    NOT NULL DEFAULT '',
    detail           TEXT    NOT NULL DEFAULT '',
    first_seen_at    TEXT    NOT NULL DEFAULT '',
    resolved_at      TEXT    NOT NULL DEFAULT '',
    last_notified_at TEXT    NOT NULL DEFAULT '',
    updated_at       TEXT    NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_alert_state_key ON alert_state(dedupe_key);

CREATE TABLE IF NOT EXISTS notifier (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    name       TEXT    NOT NULL,
    kind       TEXT    NOT NULL DEFAULT 'feishu', -- feishu | wecom | agent | webhook
    endpoint   TEXT    NOT NULL DEFAULT '',
    secret     TEXT    NOT NULL DEFAULT '',
    enabled    INTEGER NOT NULL DEFAULT 1,
    updated_at TEXT    NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_notifier_name ON notifier(name);

CREATE TABLE IF NOT EXISTS notify_log (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    notifier   TEXT    NOT NULL DEFAULT '',
    dedupe_key TEXT    NOT NULL DEFAULT '',
    level      TEXT    NOT NULL DEFAULT '',
    title      TEXT    NOT NULL DEFAULT '',
    attempts   INTEGER NOT NULL DEFAULT 1,
    ok         INTEGER NOT NULL DEFAULT 0,
    error      TEXT    NOT NULL DEFAULT '',
    created_at TEXT    NOT NULL
);

-- ===== BR-8 不变量守护 =====
CREATE TABLE IF NOT EXISTS invariant_check (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    invariant  TEXT    NOT NULL,
    api        TEXT    NOT NULL DEFAULT '',
    field_path TEXT    NOT NULL DEFAULT '',
    value      TEXT    NOT NULL DEFAULT '',
    verdict    TEXT    NOT NULL DEFAULT '',  -- ok | violated | no_signal
    read_at    TEXT    NOT NULL DEFAULT '',
    detail     TEXT    NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_invariant_check_inv ON invariant_check(invariant, read_at);

CREATE TABLE IF NOT EXISTS invariant_state (
    invariant     TEXT PRIMARY KEY,
    state         TEXT NOT NULL DEFAULT 'ok',
    first_seen_at TEXT NOT NULL DEFAULT '',
    updated_at    TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS emby_sync_audit (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    operator    TEXT    NOT NULL DEFAULT '',
    switch_name TEXT    NOT NULL DEFAULT '',
    old_value   TEXT    NOT NULL DEFAULT '',
    new_value   TEXT    NOT NULL DEFAULT '',
    reason      TEXT    NOT NULL DEFAULT '',
    created_at  TEXT    NOT NULL
);

-- ===== BR-7 出网代理（mihomo 节点健康与切换记录）=====

CREATE TABLE IF NOT EXISTS proxy_node_state (
    name        TEXT PRIMARY KEY,
    group_name  TEXT    NOT NULL DEFAULT '',
    alive       INTEGER NOT NULL DEFAULT 0,
    latency_ms  INTEGER NOT NULL DEFAULT 0,
    last_check  TEXT    NOT NULL DEFAULT '',
    detail      TEXT    NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS proxy_switch_log (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    group_name TEXT    NOT NULL DEFAULT '',
    from_node  TEXT    NOT NULL DEFAULT '',
    to_node    TEXT    NOT NULL DEFAULT '',
    reason     TEXT    NOT NULL DEFAULT '',
    created_at TEXT    NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_proxy_switch_log_time ON proxy_switch_log(created_at);

-- ===== BR-9 容量与配额 =====
CREATE TABLE IF NOT EXISTS capacity_snapshot (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    target      TEXT    NOT NULL,                  -- p115 | quark | host_disk | library_index
    total       INTEGER NOT NULL DEFAULT 0,
    used        INTEGER NOT NULL DEFAULT 0,
    free        INTEGER NOT NULL DEFAULT 0,
    source      TEXT    NOT NULL DEFAULT '',
    signal      TEXT    NOT NULL DEFAULT 'ok',     -- ok | no_signal
    detail      TEXT    NOT NULL DEFAULT '',
    captured_at TEXT    NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_capacity_target_time ON capacity_snapshot(target, captured_at);

-- ===== BR-10 统一入口与认证 =====
CREATE TABLE IF NOT EXISTS exposure_item (
    id             INTEGER PRIMARY KEY AUTOINCREMENT,
    service        TEXT    NOT NULL,
    addr           TEXT    NOT NULL DEFAULT '',
    public_visible INTEGER NOT NULL DEFAULT 0,
    auth_state     TEXT    NOT NULL DEFAULT '',
    risk_level     TEXT    NOT NULL DEFAULT '',
    updated_at     TEXT    NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_exposure_service ON exposure_item(service);

CREATE TABLE IF NOT EXISTS login_log (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    username   TEXT    NOT NULL DEFAULT '',
    ip         TEXT    NOT NULL DEFAULT '',
    ua         TEXT    NOT NULL DEFAULT '',
    ok         INTEGER NOT NULL DEFAULT 0,
    locked     INTEGER NOT NULL DEFAULT 0,
    created_at TEXT    NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_login_log_time ON login_log(ip, created_at);

CREATE TABLE IF NOT EXISTS session (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    token      TEXT    NOT NULL,
    username   TEXT    NOT NULL DEFAULT '',
    expires_at TEXT    NOT NULL DEFAULT '',
    created_at TEXT    NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_session_token ON session(token);

CREATE TABLE IF NOT EXISTS account (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    username    TEXT    NOT NULL,
    pw_hash     TEXT    NOT NULL,
    pw_salt     TEXT    NOT NULL DEFAULT '',
    must_change INTEGER NOT NULL DEFAULT 0,
    created_at  TEXT    NOT NULL,
    updated_at  TEXT    NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_account_username ON account(username);

-- ===== BR-11 报告、留存与配置快照 =====
CREATE TABLE IF NOT EXISTS report (
    id           TEXT    PRIMARY KEY,
    started_at   TEXT    NOT NULL,
    elapsed_ms   INTEGER NOT NULL DEFAULT 0,
    ok           INTEGER NOT NULL DEFAULT 0,
    summary_json TEXT    NOT NULL DEFAULT '',
    created_at   TEXT    NOT NULL
);

CREATE TABLE IF NOT EXISTS report_artifact (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    report_id  TEXT    NOT NULL DEFAULT '',
    day        TEXT    NOT NULL DEFAULT '',
    kind       TEXT    NOT NULL DEFAULT '',  -- raw | summary
    path       TEXT    NOT NULL DEFAULT '',
    bytes      INTEGER NOT NULL DEFAULT 0,
    created_at TEXT    NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_report_artifact_day ON report_artifact(day, kind);

CREATE TABLE IF NOT EXISTS config_snapshot (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    sha          TEXT    NOT NULL DEFAULT '',
    content_json TEXT    NOT NULL DEFAULT '',
    created_at   TEXT    NOT NULL
);

CREATE TABLE IF NOT EXISTS retention_policy (
    name         TEXT    PRIMARY KEY,
    raw_days     INTEGER NOT NULL DEFAULT 7,
    summary_days INTEGER NOT NULL DEFAULT 90,
    max_bytes    INTEGER NOT NULL DEFAULT 209715200,
    updated_at   TEXT    NOT NULL
);

-- ===== 115 目录纳管（LitePan/OpenList 模式）：运行时键值设置 =====
CREATE TABLE IF NOT EXISTS app_setting (
    key        TEXT PRIMARY KEY,
    value      TEXT    NOT NULL DEFAULT '',
    updated_at TEXT    NOT NULL DEFAULT ''
);
