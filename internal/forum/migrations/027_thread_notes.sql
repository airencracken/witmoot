CREATE TABLE IF NOT EXISTS thread_notes (
    topic_id INTEGER PRIMARY KEY REFERENCES topics(id) ON DELETE CASCADE,
    body TEXT NOT NULL CHECK(length(body)<=3000),
    posts TEXT NOT NULL CHECK(json_valid(posts) AND json_type(posts)='array' AND json_array_length(posts)<=10),
    revision INTEGER NOT NULL CHECK(revision>0)
);
