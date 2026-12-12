package model

import (
	"time"
)

const (
	NoteStatusPublished  = 1
	NoteStatusDeleted    = 2
	NoteAIStatusPending  = "PENDING"
	NoteAIStatusLegacy   = "LEGACY"
	NoteAIStatusPassed   = "PASSED"
	NoteAIStatusRejected = "REJECTED"
	NoteAIStatusDegraded = "DEGRADED"
)

type Note struct {
	ID             int64  `gorm:"primaryKey"`
	AuthorID       int64  `gorm:"not null;index"`
	Title          string `gorm:"size:255;not null;default:''"`
	Content        string `gorm:"type:text;not null"`
	ContentFormat  int8   `gorm:"not null;default:1" json:"content_format"`
	Images         string `gorm:"type:json"`
	Status         int8   `gorm:"not null;default:1"`
	Type           int8   `gorm:"not null;default:1"`
	LikeCount      int64  `gorm:"not null;default:0"`
	FavoriteCount  int64  `gorm:"not null;default:0"`
	CommentCount   int64  `gorm:"not null;default:0"`
	CreatedAt      time.Time
	UpdatedAt      time.Time
	PublishedAt    time.Time `gorm:"not null;index"`
	VideoURL       string    `gorm:"type:text" json:"video_url"`
	AIStatus       string    `gorm:"column:ai_status;size:20;not null;default:LEGACY"`
	AISummary      string    `gorm:"column:ai_summary;size:255;not null;default:''" json:"-"`
	AITags         []string  `gorm:"column:ai_tags;type:json;serializer:json" json:"-"`
	AIQualityScore float64   `gorm:"column:ai_quality_score;type:decimal(5,2);not null;default:50.00" json:"-"`
	ContentHash    string    `gorm:"column:content_hash;size:64;not null;default:'';index:idx_content_hash" json:"-"`
}

type AiReviewResult struct {
	Tags         []string
	Summary      string
	QualityScore float64
	ContentHash  string
}

type AIWorkflowRun struct {
	ID               int64     `gorm:"primaryKey"`
	NoteID           int64     `gorm:"column:note_id;not null;index:idx_note_id;uniqueIndex:uk_note_trace,priority:1"`
	TraceID          string    `gorm:"column:trace_id;size:64;not null;uniqueIndex:uk_note_trace,priority:2"`
	Status           string    `gorm:"column:status;size:20;not null"`
	CacheHit         bool      `gorm:"column:cache_hit;not null;default:false"`
	AuditRoute       string    `gorm:"column:audit_route;size:20;not null;default:''"`
	PromptTokens     int       `gorm:"column:prompt_tokens;not null;default:0"`
	CompletionTokens int       `gorm:"column:completion_tokens;not null;default:0"`
	LatencyMs        int       `gorm:"column:latency_ms;not null;default:0"`
	DegradeReason    string    `gorm:"column:degrade_reason;size:128;not null;default:''"`
	ErrorMessage     string    `gorm:"column:error_message;type:text"`
	CreatedAt        time.Time `gorm:"column:created_at;not null"`
	UpdatedAt        time.Time `gorm:"column:updated_at;not null"`
}

func (AIWorkflowRun) TableName() string {
	return "ai_workflow_runs"
}

func PublicNoteAIStatuses() []string {
	return []string{NoteAIStatusLegacy, NoteAIStatusPassed, NoteAIStatusDegraded}
}

func (n Note) IsPublic() bool {
	if n.Status != NoteStatusPublished {
		return false
	}
	for _, status := range PublicNoteAIStatuses() {
		if n.AIStatus == status {
			return true
		}
	}
	return false
}

func (n Note) CanView(userID int64) bool {
	return n.Status == NoteStatusPublished && (n.IsPublic() || (userID > 0 && n.AuthorID == userID))
}

type NoteLike struct {
	ID        int64 `gorm:"primaryKey"`
	NoteID    int64 `gorm:"not null;index:idx_note_likes_note_id;uniqueIndex:uk_note_user_like,priority:1"`
	UserID    int64 `gorm:"not null;index:idx_note_likes_user_id;uniqueIndex:uk_note_user_like,priority:2"`
	CreatedAt time.Time
}

type NoteFavorite struct {
	ID        int64 `gorm:"primaryKey"`
	NoteID    int64 `gorm:"not null;index:idx_note_favorites_note_id;uniqueIndex:uk_note_user_favorite,priority:1"`
	UserID    int64 `gorm:"not null;index:idx_note_favorites_user_id;uniqueIndex:uk_note_user_favorite,priority:2"`
	CreatedAt time.Time
}
type NoteComment struct {
	ID            int64  `gorm:"primaryKey"`
	NoteID        int64  `gorm:"not null;index:idx_note_comments_note_id_id,priority:1"`
	UserID        int64  `gorm:"not null;index:idx_note_comments_user_id"`
	ParentID      int64  `gorm:"not null;default:0;index:idx_note_comments_parent_id"`
	ReplyToUserID int64  `gorm:"not null;default:0;index:idx_note_comments_reply_to_user_id"`
	Content       string `gorm:"type:text;not null"`
	Status        int16  `gorm:"not null;default:1"`
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

func (NoteLike) TableName() string {
	return "note_likes"
}

func (NoteFavorite) TableName() string {
	return "note_favorites"
}

func (Note) TableName() string {
	return "notes"
}
func (NoteComment) TableName() string {
	return "note_comments"
}
