CREATE TABLE videos (
    id TEXT PRIMARY KEY,
    scope TEXT NOT NULL,
    profile TEXT NOT NULL,
    generation INTEGER NOT NULL,
    identity TEXT NOT NULL,
    alias TEXT NOT NULL,
    source TEXT NOT NULL,
    title TEXT NOT NULL,
    extractor TEXT NOT NULL,
    video_id TEXT NOT NULL,
    channel_id TEXT NOT NULL,
    uploader TEXT NOT NULL,
    metadata BLOB,
    imported INTEGER NOT NULL,
    external INTEGER NOT NULL,
    external_path TEXT NOT NULL
);
CREATE INDEX video_identity ON videos(scope,identity);
CREATE INDEX video_profile ON videos(profile,generation);
CREATE TABLE aliases (
    video TEXT NOT NULL REFERENCES videos(id) ON DELETE CASCADE,
    digest TEXT NOT NULL,
    PRIMARY KEY(digest,video)
);
CREATE INDEX aliases_video ON aliases(video);
CREATE TABLE variants (
    id TEXT PRIMARY KEY REFERENCES videos(id) ON DELETE CASCADE,
    cache_key TEXT NOT NULL,
    ext TEXT NOT NULL,
    video_codec TEXT NOT NULL,
    audio_codec TEXT NOT NULL,
    etag TEXT NOT NULL,
    policy TEXT NOT NULL,
    state TEXT NOT NULL CHECK(state IN ('partial','ready','deleting')),
    quality TEXT NOT NULL,
    size INTEGER NOT NULL,
    bytes INTEGER NOT NULL DEFAULT 0,
    bitrate INTEGER NOT NULL,
    duration REAL NOT NULL,
    fps REAL NOT NULL,
    height INTEGER NOT NULL,
    pinned INTEGER NOT NULL,
    is_primary INTEGER NOT NULL,
    last_access INTEGER NOT NULL
);
CREATE INDEX variant_key ON variants(cache_key);
CREATE INDEX variant_lru ON variants(last_access);
CREATE TABLE ranges (
    variant TEXT NOT NULL REFERENCES variants(id) ON DELETE CASCADE,
    start INTEGER NOT NULL CHECK(start>=0),
    end INTEGER NOT NULL CHECK(end>start),
    PRIMARY KEY(variant,start)
);
