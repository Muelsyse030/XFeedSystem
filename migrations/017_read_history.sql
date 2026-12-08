CREATE TABLE note_view_history (
    user_id        BIGINT      NOT NULL,
    note_id        BIGINT      NOT NULL,
    last_viewed_at DATETIME(6) NOT NULL,

    PRIMARY KEY (user_id, note_id),
    KEY idx_history_user_recent (
        user_id, last_viewed_at DESC, note_id DESC
    ),
    KEY idx_history_note (note_id),

    CONSTRAINT fk_history_user
        FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE CASCADE,
    CONSTRAINT fk_history_note
        FOREIGN KEY (note_id) REFERENCES notes (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;