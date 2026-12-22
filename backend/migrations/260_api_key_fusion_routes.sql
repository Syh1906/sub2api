-- 每个公开型号只绑定一个来源。分组变更后旧映射失效，不能沿用新的费率。
CREATE TABLE IF NOT EXISTS api_key_fusion_routes (
    fusion_key_id BIGINT NOT NULL REFERENCES api_keys(id) ON DELETE CASCADE,
    model TEXT NOT NULL,
    source_key_id BIGINT NOT NULL REFERENCES api_keys(id) ON DELETE CASCADE,
    group_id BIGINT NOT NULL REFERENCES groups(id) ON DELETE CASCADE,
    PRIMARY KEY (fusion_key_id, model),
    CHECK (fusion_key_id <> source_key_id)
);

CREATE INDEX IF NOT EXISTS api_key_fusion_routes_source_idx ON api_key_fusion_routes(source_key_id);
