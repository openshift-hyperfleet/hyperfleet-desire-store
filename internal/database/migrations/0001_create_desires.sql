CREATE TABLE desire_store.desires (
    management_cluster text COLLATE "C" NOT NULL,
    type text COLLATE "C" NOT NULL CHECK (type IN ('apply', 'delete', 'read')),
    "group" text COLLATE "C" NOT NULL,
    resource text COLLATE "C" NOT NULL,
    namespace text COLLATE "C" NOT NULL,
    name bytea NOT NULL,
    owner bytea NOT NULL,
    origin_id bytea NOT NULL,
    target_version bytea,
    generation bigint NOT NULL CHECK (generation > 0),
    version bigint NOT NULL CHECK (version > 0),
    spec jsonb,
    status jsonb,
    apply_kube_content bytea,
    read_kube_content bytea,
    PRIMARY KEY (management_cluster, type, "group", resource, namespace, name)
) WITH (autovacuum_vacuum_threshold = 50, autovacuum_vacuum_scale_factor = 0.02);

-- The primary key also serves partition/type listings. These two indexes
-- serve prefix deletes where type and the other prefix are optional.
CREATE INDEX desires_partition_group_idx
    ON desire_store.desires (management_cluster, "group" text_pattern_ops);
CREATE INDEX desires_partition_resource_idx
    ON desire_store.desires (management_cluster, resource text_pattern_ops);
