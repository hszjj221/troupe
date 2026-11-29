package taskdb

const schema = `
CREATE TABLE IF NOT EXISTS tasks (
 id TEXT PRIMARY KEY,
 state TEXT NOT NULL,
 projection BLOB NOT NULL
);
CREATE TABLE IF NOT EXISTS steps (
 id TEXT PRIMARY KEY,
 task_id TEXT NOT NULL REFERENCES tasks(id),
 record BLOB NOT NULL,
 outcome BLOB
);
CREATE TABLE IF NOT EXISTS execution_slot (
 singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
 step_id TEXT NOT NULL REFERENCES steps(id)
);
CREATE TABLE IF NOT EXISTS evidence (
 id TEXT PRIMARY KEY,
 task_id TEXT NOT NULL REFERENCES tasks(id),
 record BLOB NOT NULL
);
CREATE TABLE IF NOT EXISTS deliveries (
 task_id TEXT NOT NULL REFERENCES tasks(id),
 record BLOB NOT NULL
);
CREATE INDEX IF NOT EXISTS steps_task ON steps(task_id);
CREATE INDEX IF NOT EXISTS evidence_task ON evidence(task_id);
CREATE INDEX IF NOT EXISTS deliveries_task ON deliveries(task_id);
`
