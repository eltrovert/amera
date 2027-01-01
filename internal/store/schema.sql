create table if not exists sessions (
  id integer primary key,
  -- '<harness>:<session id from the harness>', so two harnesses cannot collide.
  key text not null unique,
  project text not null,
  -- Git owner of the project, which names its company; empty when unknown.
  owner text not null default '' collate nocase,
  harness text not null,
  machine text not null,
  started_at text not null,
  updated_at text not null,
  request text not null default '',
  investigated text not null default '',
  learned text not null default '',
  completed text not null default '',
  next_steps text not null default '',
  notes text not null default '',
  -- A test or scheduled run. Kept, but not shown to a new session.
  oneoff integer not null default 0
);
create index if not exists sessions_project on sessions(project, updated_at desc);

create table if not exists memories (
  id integer primary key,
  session_id integer references sessions(id),
  project text not null,
  owner text not null default '' collate nocase,
  area text not null default 'unknown' check (area in ('work', 'personal', 'unknown')),
  type text not null check (type in ('bugfix', 'change', 'decision', 'discovery', 'feature', 'refactor', 'review')),
  title text not null,
  subtitle text not null default '',
  narrative text not null,
  -- JSON arrays of strings.
  facts text not null default '[]',
  concepts text not null default '[]',
  files_read text not null default '[]',
  files_modified text not null default '[]',
  harness text not null,
  machine text not null,
  model text not null default '',
  created_at text not null,
  -- sha256 of project, title and narrative; storing the same memory twice is a no-op.
  content_hash text not null unique,
  -- Hidden from search and context, never deleted, so a bad agent cannot erase history.
  hidden_at text,
  -- The memory that took its place. Left out of search and context, still readable by id.
  replaced_by integer
);
create index if not exists memories_project on memories(project, created_at desc);
create index if not exists memories_created on memories(created_at desc);

create virtual table if not exists memories_fts using fts5(
  title, subtitle, narrative, facts, concepts,
  content='memories', content_rowid='id'
);
create trigger if not exists memories_ai after insert on memories begin
  insert into memories_fts(rowid, title, subtitle, narrative, facts, concepts)
  values (new.id, new.title, new.subtitle, new.narrative, new.facts, new.concepts);
end;
create trigger if not exists memories_ad after delete on memories begin
  insert into memories_fts(memories_fts, rowid, title, subtitle, narrative, facts, concepts)
  values ('delete', old.id, old.title, old.subtitle, old.narrative, old.facts, old.concepts);
end;
create trigger if not exists memories_au after update of title, subtitle, narrative, facts, concepts on memories begin
  insert into memories_fts(memories_fts, rowid, title, subtitle, narrative, facts, concepts)
  values ('delete', old.id, old.title, old.subtitle, old.narrative, old.facts, old.concepts);
  insert into memories_fts(rowid, title, subtitle, narrative, facts, concepts)
  values (new.id, new.title, new.subtitle, new.narrative, new.facts, new.concepts);
end;

-- Turns waiting for the model, already scrubbed. Deleted once their memories are written.
create table if not exists turns (
  id integer primary key,
  -- Chosen by the client, so a resent turn is stored once.
  uid text not null unique,
  machine text not null,
  payload text not null,
  attempts integer not null default 0,
  not_before text not null,
  last_error text not null default '',
  dead_at text,
  created_at text not null
);

-- Uids of finished turns, so a client that resends one after it was processed is still ignored.
create table if not exists turns_done (
  uid text primary key,
  done_at text not null
);

-- Rules taught by a correction.
create table if not exists lessons (
  id integer primary key,
  rule text not null,
  why text not null default '',
  scope text not null default 'project' check (scope in ('project', 'company', 'everywhere')),
  project text not null,
  owner text not null default '' collate nocase,
  status text not null default 'proposed' check (status in ('proposed', 'active', 'retired')),
  replaced_by integer references lessons(id),
  -- The lint rule, test or hook that now enforces it.
  enforced_by text not null default '',
  created_at text not null
);

-- One row per session in which a lesson came up, with the words that taught it.
create table if not exists lesson_cases (
  id integer primary key,
  lesson_id integer not null references lessons(id),
  session_key text not null,
  project text not null,
  quote text not null,
  harness text not null,
  machine text not null,
  -- 1 when the harness says a person typed the prompt.
  person integer not null default 0,
  at text not null,
  unique (lesson_id, session_key)
);

create table if not exists tokens (
  machine text primary key,
  sha256 text not null unique,
  created_at text not null,
  revoked_at text
);
