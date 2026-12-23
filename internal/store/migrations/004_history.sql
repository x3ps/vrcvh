CREATE TABLE history (
    seq INTEGER PRIMARY KEY,
    id TEXT NOT NULL UNIQUE,
    video_id TEXT REFERENCES videos(id) ON DELETE SET NULL,
    source TEXT NOT NULL COLLATE NOCASE,
    watched_at INTEGER NOT NULL,
    ip TEXT
);
CREATE INDEX history_source ON history(source,seq);
CREATE INDEX history_expiry ON history(watched_at);

-- Lifetime totals are independent of history retention.
CREATE TABLE stats (
    id INTEGER PRIMARY KEY CHECK(id=1),
    resolves INTEGER NOT NULL
);
INSERT INTO stats VALUES(1,0);
