-- create "streaming_cache" table
CREATE TABLE "streaming_cache" (
  "id" character(26) NOT NULL,
  "namespace" character varying NOT NULL,
  "created_at" timestamptz NOT NULL,
  "updated_at" timestamptz NOT NULL,
  "deleted_at" timestamptz NULL,
  "identifier" character varying NOT NULL,
  "query_hash" character varying NOT NULL,
  "from" timestamptz NOT NULL,
  "cached_event_time_to" timestamptz NOT NULL,
  "stored_at_cutoff" timestamptz NOT NULL,
  "value" numeric NOT NULL,
  "version" bigint NOT NULL DEFAULT 1,
  PRIMARY KEY ("id")
);
-- create index "streaming_cache_identity" to table: "streaming_cache"
CREATE UNIQUE INDEX "streaming_cache_identity" ON "streaming_cache" ("namespace", "identifier", "query_hash", "from") WHERE (deleted_at IS NULL);
-- create index "streamingcache_id" to table: "streaming_cache"
CREATE UNIQUE INDEX "streamingcache_id" ON "streaming_cache" ("id");
-- create index "streamingcache_namespace" to table: "streaming_cache"
CREATE INDEX "streamingcache_namespace" ON "streaming_cache" ("namespace");
