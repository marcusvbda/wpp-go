-- Datas são texto em UTC com milissegundos (2006-01-02T15:04:05.000Z), que se
-- ordena como texto. Texto vazio significa "sem data".
--
-- As chaves estrangeiras incluem o tenant_id, para o banco recusar uma linha que
-- aponte para dados de outro tenant.

CREATE TABLE conversations (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    tenant_id       TEXT    NOT NULL,
    channel         TEXT    NOT NULL,
    chat_id         TEXT    NOT NULL,
    phone           TEXT    NOT NULL DEFAULT '',
    name            TEXT    NOT NULL DEFAULT '',
    state           TEXT    NOT NULL DEFAULT 'bot' CHECK (state IN ('bot', 'human', 'paused')),
    unread          INTEGER NOT NULL DEFAULT 0,
    last_message_at TEXT    NOT NULL DEFAULT '',
    created_at      TEXT    NOT NULL,
    updated_at      TEXT    NOT NULL,
    UNIQUE (tenant_id, channel, chat_id),
    UNIQUE (tenant_id, id)
);

CREATE INDEX conversations_recent ON conversations (tenant_id, last_message_at, id);

CREATE TABLE messages (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    tenant_id       TEXT    NOT NULL,
    conversation_id INTEGER NOT NULL,
    direction       TEXT    NOT NULL,
    author          TEXT    NOT NULL,
    text            TEXT    NOT NULL,
    media_type      TEXT    NOT NULL,
    external_id     TEXT    NOT NULL,
    status          TEXT    NOT NULL,
    created_at      TEXT    NOT NULL,
    FOREIGN KEY (tenant_id, conversation_id) REFERENCES conversations (tenant_id, id)
);

-- Envio que falhou não tem ID externo, por isso o vazio fica fora da unicidade.
CREATE UNIQUE INDEX messages_external ON messages (tenant_id, conversation_id, external_id)
    WHERE external_id <> '';

CREATE INDEX messages_conversation ON messages (tenant_id, conversation_id, id);

CREATE TABLE runs (
    id                  INTEGER PRIMARY KEY AUTOINCREMENT,
    tenant_id           TEXT    NOT NULL,
    channel             TEXT    NOT NULL,
    sender              TEXT    NOT NULL,
    message_id          TEXT    NOT NULL,
    conversation_id     INTEGER, -- nulo quando nenhuma conversa foi criada
    kind                TEXT    NOT NULL,
    source              TEXT    NOT NULL,
    reason_code         TEXT    NOT NULL,
    reason              TEXT    NOT NULL,
    reply               TEXT    NOT NULL,
    blocked_reply       TEXT    NOT NULL,
    summary             TEXT    NOT NULL,
    mock                INTEGER NOT NULL,
    model               TEXT    NOT NULL,
    input_tokens        INTEGER NOT NULL,
    cached_input_tokens INTEGER NOT NULL,
    output_tokens       INTEGER NOT NULL,
    cost_usd            REAL, -- nulo quando o custo é desconhecido
    latency_ns          INTEGER NOT NULL,
    delivery            TEXT    NOT NULL,
    created_at          TEXT    NOT NULL,
    UNIQUE (tenant_id, id),
    FOREIGN KEY (tenant_id, conversation_id) REFERENCES conversations (tenant_id, id)
);

CREATE INDEX runs_recent ON runs (tenant_id, id);
CREATE INDEX runs_source ON runs (tenant_id, source, id);
CREATE INDEX runs_conversation ON runs (tenant_id, conversation_id, id);

CREATE TABLE tool_calls (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    tenant_id  TEXT    NOT NULL,
    run_id     INTEGER NOT NULL,
    name       TEXT    NOT NULL,
    args       TEXT    NOT NULL,
    text       TEXT    NOT NULL,
    ok         INTEGER NOT NULL,
    mock       INTEGER NOT NULL,
    error      TEXT    NOT NULL,
    latency_ns INTEGER NOT NULL,
    FOREIGN KEY (tenant_id, run_id) REFERENCES runs (tenant_id, id)
);

CREATE INDEX tool_calls_run ON tool_calls (tenant_id, run_id, id);

CREATE TABLE actions (
    id        INTEGER PRIMARY KEY AUTOINCREMENT,
    tenant_id TEXT    NOT NULL,
    run_id    INTEGER NOT NULL,
    type      TEXT    NOT NULL,
    recipient TEXT    NOT NULL,
    text      TEXT    NOT NULL,
    name      TEXT    NOT NULL,
    data      TEXT    NOT NULL, -- objeto JSON, ou vazio
    status    TEXT    NOT NULL,
    error     TEXT    NOT NULL,
    FOREIGN KEY (tenant_id, run_id) REFERENCES runs (tenant_id, id)
);

CREATE INDEX actions_run ON actions (tenant_id, run_id, id);

CREATE TABLE handoffs (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    tenant_id       TEXT    NOT NULL,
    conversation_id INTEGER NOT NULL,
    reason_code     TEXT    NOT NULL,
    reason          TEXT    NOT NULL,
    summary         TEXT    NOT NULL,
    created_at      TEXT    NOT NULL,
    resolved_at     TEXT    NOT NULL DEFAULT '', -- vazio enquanto aberto
    FOREIGN KEY (tenant_id, conversation_id) REFERENCES conversations (tenant_id, id)
);

CREATE INDEX handoffs_conversation ON handoffs (tenant_id, conversation_id, id);

CREATE TABLE leads (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    tenant_id       TEXT    NOT NULL,
    conversation_id INTEGER,
    kind            TEXT    NOT NULL,
    name            TEXT    NOT NULL,
    phone           TEXT    NOT NULL,
    data            TEXT    NOT NULL, -- objeto JSON, ou vazio
    created_at      TEXT    NOT NULL,
    FOREIGN KEY (tenant_id, conversation_id) REFERENCES conversations (tenant_id, id)
);

CREATE TABLE session_state (
    tenant_id TEXT PRIMARY KEY,
    state     TEXT NOT NULL,
    phone     TEXT NOT NULL,
    since     TEXT NOT NULL
);
