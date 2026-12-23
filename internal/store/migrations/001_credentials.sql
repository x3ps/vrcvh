CREATE TABLE credential_key (
    id INTEGER PRIMARY KEY CHECK(id=1),
    verifier BLOB NOT NULL,
    messages INTEGER NOT NULL CHECK(messages BETWEEN 0 AND 4294967295)
);

CREATE TABLE server_cookie_profiles (
    name TEXT PRIMARY KEY,
    id TEXT NOT NULL UNIQUE,
    fingerprint BLOB NOT NULL,
    generation INTEGER NOT NULL CHECK(generation>0)
);
