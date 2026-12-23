CREATE TABLE job_queue (
    id INTEGER PRIMARY KEY CHECK(id=1),
    paused INTEGER NOT NULL CHECK(paused IN (0,1))
);
INSERT INTO job_queue VALUES(1,0);
CREATE TABLE jobs (
    seq INTEGER PRIMARY KEY,
    id TEXT NOT NULL UNIQUE,
    scope TEXT NOT NULL,
    quality TEXT NOT NULL,
    pin INTEGER NOT NULL CHECK(pin IN (0,1)),
    auto INTEGER NOT NULL CHECK(auto IN (0,1)),
    state TEXT NOT NULL CHECK(state IN ('queued','running','paused','ready','failed','cancelled')),
    digest TEXT,
    ciphertext BLOB,
    video_id TEXT REFERENCES videos(id) ON DELETE SET NULL,
    bytes INTEGER NOT NULL DEFAULT 0,
    total INTEGER NOT NULL DEFAULT 0,
    error TEXT NOT NULL DEFAULT '',
    CHECK((state IN ('queued','running','paused')) = (ciphertext IS NOT NULL)),
    CHECK((digest IS NULL) = (ciphertext IS NULL))
);
CREATE UNIQUE INDEX jobs_pending ON jobs(scope,quality,pin,digest) WHERE digest IS NOT NULL;
CREATE INDEX jobs_dispatch ON jobs(auto,seq) WHERE state='queued';
