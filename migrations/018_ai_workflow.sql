-- 1. notes 表扩展 AI 处理字段
ALTER TABLE notes
    ADD COLUMN content_hash VARCHAR(64) NOT NULL DEFAULT '' COMMENT '标题+正文 SHA-256，用于缓存与幂等',
    ADD COLUMN ai_status VARCHAR(20) NOT NULL DEFAULT 'LEGACY' COMMENT 'PENDING/PROCESSING/PASSED/REJECTED/DEGRADED/LEGACY',
    ADD COLUMN ai_tags JSON NULL COMMENT 'AI 提取的结构化话题标签列表',
    ADD COLUMN ai_summary VARCHAR(255) NOT NULL DEFAULT '' COMMENT 'AI 生成的内容摘要',
    ADD COLUMN ai_quality_score DECIMAL(5,2) NOT NULL DEFAULT 50.00 COMMENT '冷启动内容质量分 0-100',
    ADD INDEX idx_content_hash (content_hash),
    ADD INDEX idx_ai_status (ai_status);

-- 2. AI Workflow 执行追踪表（观测耗时、Token 消耗、路由策略与降级原因）
CREATE TABLE ai_workflow_runs (
    id BIGINT PRIMARY KEY AUTO_INCREMENT,
    note_id BIGINT NOT NULL,
    trace_id VARCHAR(64) NOT NULL,
    status VARCHAR(20) NOT NULL COMMENT 'RUNNING/SUCCESS/REJECTED/DEGRADED/FAILED',
    cache_hit TINYINT(1) NOT NULL DEFAULT 0,
    audit_route VARCHAR(20) NOT NULL DEFAULT '' COMMENT 'RULE/SMALL_MODEL/LARGE_MODEL',
    prompt_tokens INT NOT NULL DEFAULT 0,
    completion_tokens INT NOT NULL DEFAULT 0,
    latency_ms INT NOT NULL DEFAULT 0,
    degrade_reason VARCHAR(128) NOT NULL DEFAULT '',
    error_message TEXT NULL,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
    UNIQUE KEY uk_note_trace (note_id, trace_id),
    INDEX idx_note_id (note_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;