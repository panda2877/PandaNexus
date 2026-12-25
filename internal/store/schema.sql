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
