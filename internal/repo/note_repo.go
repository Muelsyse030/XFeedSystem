package repo

import (
	"XFeedSystem/internal/events"
	"XFeedSystem/internal/model"
	"XFeedSystem/internal/outbox"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type NoteRepo interface {
	Create(ctx context.Context, note *model.Note, mentionNames []string) (*model.Note, error)
	GetByID(ctx context.Context, id int64) (*model.Note, error)
	DeleteByID(ctx context.Context, id int64, authorID int64) error
	ListByAuthorID(ctx context.Context, authorID int64, cursor int64, limit int) ([]*model.Note, error)
	UpdataByAuthorID(ctx context.Context, noteID, authorID int64, title, content, images string, noteType int8, videoURL string, contentFormat int8) error
	Like(ctx context.Context, noteID int64, userID int64, authorID int64) (bool, error)
	Unlike(ctx context.Context, noteID int64, userID int64, authorID int64) (bool, error)
	IsLiked(ctx context.Context, noteID int64, userID int64) (bool, error)

	Favorite(ctx context.Context, noteID int64, userID int64, authorID int64) (bool, error)
	Unfavorite(ctx context.Context, noteID, userID int64, authorID int64) (bool, error)
	IsFavorite(ctx context.Context, noteID, userID int64) (bool, error)
	FavoriteList(ctx context.Context, userID int64, cursor int64, limit int) ([]*model.Note, int64, error)

	CreateComment(ctx context.Context, userID, noteID, parentID, replyToUserID int64, content string, noteAuthorID int64, mentionNames []string) (*model.NoteComment, error)
	GetCommentByID(ctx context.Context, commentID int64) (*model.NoteComment, error)
	ListCommentsByNoteID(ctx context.Context, noteID, cursor int64, limit int) ([]*model.NoteComment, error)
	ListRepliesByParentID(ctx context.Context, noteID, parentID int64, limit int) ([]*model.NoteComment, error)
	DeleteComment(ctx context.Context, commentID int64, userID int64) error

	InsertNoteVersion(ctx context.Context, v *model.NoteVersion) error
	ListNoteVersions(ctx context.Context, noteID, cursor int64, limit int) ([]*model.NoteVersion, int64, error)
	GetNoteVersion(ctx context.Context, id, noteID int64) (*model.NoteVersion, error)
	TrimNoteVersions(ctx context.Context, noteID int64, keep int) error
	RecordRead(ctx context.Context, userID int64, noteID int64) error
	GetHistoryList(ctx context.Context, userID int64, before *model.FeedCursor, limit int) ([]model.NoteHistoryItem, error)

	UpdateAIStatusAndPublishi(ctx context.Context, noteID int64, authorID int64, aistatus string, airesult *model.AiReviewResult) (bool, error)
	CreateAIWorkflowRun(ctx context.Context, run *model.AIWorkflowRun) error
}
type GormNoteRepo struct {
	db     *gorm.DB
	outbox *outbox.Repo
}

func NewGormNoteRepo(db *gorm.DB, outbox *outbox.Repo) *GormNoteRepo {
	return &GormNoteRepo{
		db:     db,
		outbox: outbox,
	}
}
func (r *GormNoteRepo) Create(ctx context.Context, note *model.Note, mentionNames []string) (*model.Note, error) {
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(note).Error; err != nil {
			return err
		}
		return r.outbox.EnqueueTx(ctx, tx, events.NoteCreated, events.Payload{
			NoteID:       note.ID, // AUTO_INCREMENT 已回填
			AuthorID:     note.AuthorID,
			ActorID:      note.AuthorID,
			MentionNames: mentionNames,
		})
	})
	return note, err
}

func (r *GormNoteRepo) ListByAuthorID(ctx context.Context, authorID int64, cursor int64, limit int) ([]*model.Note, error) {
	if limit <= 0 || limit > 50 {
		limit = 10
	}
	db := r.db.WithContext(ctx).
		Where("author_id = ? AND status = ? AND ai_status IN ?", authorID, model.NoteStatusPublished, model.PublicNoteAIStatuses())

	if cursor > 0 {
		db = db.Where("id < ?", cursor)
	}
	var notes []*model.Note
	err := db.Order("id DESC").
		Limit(limit).
		Find(&notes).Error
	if err != nil {
		return nil, err
	}

	return notes, nil
}

func (r *GormNoteRepo) GetByID(ctx context.Context, id int64) (*model.Note, error) {
	var note model.Note
	err := r.db.WithContext(ctx).First(&note, id).Error
	if err != nil {
		return nil, err
	}
	return &note, nil
}
func (r *GormNoteRepo) DeleteByID(ctx context.Context, id int64, authorID int64) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&model.Note{}).
			Where("id = ? AND author_id = ? AND status = ?", id, authorID, model.NoteStatusPublished).
			Updates(map[string]interface{}{"status": model.NoteStatusDeleted}).Error; err != nil {
			return err
		}
		return r.outbox.EnqueueTx(ctx, tx, events.NoteDeleted, events.Payload{
			NoteID: id, AuthorID: authorID,
		})
	})
}
func (r *GormNoteRepo) Like(ctx context.Context, noteID, userID, authorID int64) (created bool, err error) {
	err = r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		like := &model.NoteLike{
			NoteID: noteID,
			UserID: userID,
		}
		res := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(like)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			created = false
			return nil
		}
		created = true
		return r.outbox.EnqueueTx(ctx, tx, events.NoteLiked, events.Payload{
			NoteID: noteID, ActorID: userID, AuthorID: authorID,
		})
	})
	return created, err
}

func (r *GormNoteRepo) Unlike(ctx context.Context, noteID, userID, authorID int64) (deleted bool, err error) {
	err = r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		res := tx.Where("note_id = ? AND user_id = ?", noteID, userID).Delete(&model.NoteLike{})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			deleted = false
			return nil
		}
		deleted = true
		return r.outbox.EnqueueTx(ctx, tx, events.NoteUnliked, events.Payload{
			NoteID: noteID, AuthorID: authorID, ActorID: userID,
		})
	})
	return deleted, err
}

func (r *GormNoteRepo) IsLiked(ctx context.Context, noteID int64, userID int64) (bool, error) {
	var cnt int64
	err := r.db.WithContext(ctx).
		Model(&model.NoteLike{}).
		Where("note_id = ? AND user_id = ?", noteID, userID).
		Count(&cnt).Error
	if err != nil {
		return false, err
	}
	return cnt > 0, nil
}

func (r *GormNoteRepo) Favorite(ctx context.Context, noteID, userID, authorID int64) (created bool, err error) {
	err = r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		favorite := &model.NoteFavorite{
			NoteID: noteID,
			UserID: userID,
		}
		res := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(favorite)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			created = false
			return nil
		}
		created = true
		return r.outbox.EnqueueTx(ctx, tx, events.NoteFavorited, events.Payload{
			NoteID: noteID, ActorID: userID, AuthorID: authorID,
		})
	})
	return created, err
}
func (r *GormNoteRepo) Unfavorite(ctx context.Context, noteID, userID, authorID int64) (deleted bool, err error) {
	err = r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		res := tx.Where("note_id = ? AND user_id = ?", noteID, userID).Delete(&model.NoteFavorite{})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			deleted = false
			return nil
		}
		deleted = true
		return r.outbox.EnqueueTx(ctx, tx, events.NoteUnfavorited, events.Payload{
			NoteID: noteID, ActorID: userID, AuthorID: authorID,
		})
	})
	return deleted, err
}
func (r *GormNoteRepo) IsFavorite(ctx context.Context, noteID, userID int64) (bool, error) {
	var cnt int64
	err := r.db.WithContext(ctx).
		Model(&model.NoteFavorite{}).
		Where("note_id = ? AND user_id = ?", noteID, userID).
		Count(&cnt).Error
	return cnt > 0, err
}

func (r *GormNoteRepo) FavoriteList(ctx context.Context, userID int64, cursor int64, limit int) ([]*model.Note, int64, error) {
	if limit <= 0 || limit > 50 {
		limit = 10
	}
	var favs []model.NoteFavorite
	q := r.db.WithContext(ctx).Where("user_id = ?", userID)
	if cursor > 0 {
		q = q.Where("id < ?", cursor)
	}
	if err := q.Order("id DESC").Limit(limit).Find(&favs).Error; err != nil {
		return nil, 0, err
	}
	if len(favs) == 0 {
		return []*model.Note{}, 0, nil
	}
	nextCursor := favs[len(favs)-1].ID

	ids := make([]int64, len(favs))
	for i, f := range favs {
		ids[i] = f.NoteID
	}
	var notes []*model.Note
	if err := r.db.WithContext(ctx).
		Where("id IN ? AND status = ? AND ai_status IN ?", ids, model.NoteStatusPublished, model.PublicNoteAIStatuses()).
		Find(&notes).Error; err != nil {
		return nil, 0, err
	}
	byID := make(map[int64]*model.Note, len(notes))
	for _, n := range notes {
		byID[n.ID] = n
	}
	out := make([]*model.Note, 0, len(favs))
	for _, f := range favs {
		if n, ok := byID[f.NoteID]; ok {
			out = append(out, n)
		}
	}
	return out, nextCursor, nil
}
func (r *GormNoteRepo) CreateComment(ctx context.Context, userID, noteID, parentID, replyToUserID int64, content string, noteAuthorID int64, mentionNames []string) (*model.NoteComment, error) {
	comment := &model.NoteComment{
		NoteID:        noteID,
		UserID:        userID,
		ParentID:      parentID,
		ReplyToUserID: replyToUserID,
		Content:       content,
	}
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(comment).Error; err != nil {
			return err
		}
		// 一级评论计数不再同步更新：由 Counter Worker 处理（parent_id=0 才 +1）
		return r.outbox.EnqueueTx(ctx, tx, events.CommentCreated, events.Payload{
			NoteID:        noteID,
			AuthorID:      noteAuthorID,
			ActorID:       userID,
			CommentID:     comment.ID,
			ParentID:      parentID,
			ReplyToUserID: replyToUserID,
			MentionNames:  mentionNames,
		})
	})
	return comment, err
}

func (r *GormNoteRepo) GetCommentByID(ctx context.Context, commentID int64) (*model.NoteComment, error) {
	var comment model.NoteComment
	if err := r.db.WithContext(ctx).
		Model(&model.NoteComment{}).
		First(&comment, commentID).Error; err != nil {
		return nil, err
	}
	return &comment, nil
}
func (r *GormNoteRepo) ListCommentsByNoteID(ctx context.Context, noteID, cursor int64, limit int) ([]*model.NoteComment, error) {
	if limit <= 0 || limit > 50 {
		limit = 10
	}
	q := r.db.WithContext(ctx).Where("note_id = ? AND parent_id = 0 AND status = ?", noteID, model.NoteStatusPublished)
	if cursor > 0 {
		q = q.Where("id < ?", cursor)
	}
	var comments []*model.NoteComment
	if err := q.Order("id DESC").Limit(limit).Find(&comments).Error; err != nil {
		return nil, err
	}
	return comments, nil
}

func (r *GormNoteRepo) ListRepliesByParentID(ctx context.Context, noteID, parentID int64, limit int) ([]*model.NoteComment, error) {
	if limit <= 0 || limit > 50 {
		limit = 10
	}
	var replies []*model.NoteComment
	if err := r.db.WithContext(ctx).
		Where("note_id = ? AND parent_id = ? AND status = ?", noteID, parentID, model.NoteStatusPublished).
		Order("id ASC").
		Limit(limit).
		Find(&replies).Error; err != nil {
		return nil, err
	}
	return replies, nil
}
func (r *GormNoteRepo) DeleteComment(ctx context.Context, commentID int64, userID int64) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var cm model.NoteComment
		if err := tx.Where("id = ? AND user_id = ? AND status = ?",
			commentID, userID, model.NoteStatusPublished).First(&cm).Error; err != nil {
			return err
		}
		if err := tx.Model(&cm).Update("status", model.NoteStatusDeleted).Error; err != nil {
			return err
		}
		// 计数由 Counter Worker 处理；必须把 ParentID 放进事件，worker 才能判断是否减 comment_count
		return r.outbox.EnqueueTx(ctx, tx, events.CommentDeleted, events.Payload{
			NoteID: cm.NoteID, CommentID: commentID, ActorID: userID, ParentID: cm.ParentID,
		})
	})
}

func (r *GormNoteRepo) UpdataByAuthorID(ctx context.Context, noteID, authorID int64, title, content, images string, noteType int8, videoURL string, contentFormat int8) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		res := tx.Model(&model.Note{}).
			Where("id = ? AND author_id = ? AND status = ?", noteID, authorID, model.NoteStatusPublished).
			Updates(map[string]interface{}{
				"title":          title,
				"content":        content,
				"images":         images,
				"type":           noteType,
				"video_url":      videoURL,
				"content_format": contentFormat,
			})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return gorm.ErrRecordNotFound // 保持原有语义
		}
		return r.outbox.EnqueueTx(ctx, tx, events.NoteUpdated, events.Payload{
			NoteID: noteID, AuthorID: authorID,
		})
	})
}

func (r *GormNoteRepo) TrimNoteVersions(ctx context.Context, noteID int64, keep int) error {
	//TODO implement me
	return r.db.WithContext(ctx).Exec(`
		DELETE FROM note_versions
		WHERE note_id = ? AND id NOT IN (
			SELECT id FROM (
				SELECT id FROM note_versions
				WHERE note_id = ?
				ORDER BY id DESC
				LIMIT ?
			) t
		)`, noteID, noteID, keep).Error
}

func (r *GormNoteRepo) GetNoteVersion(ctx context.Context, id, noteID int64) (*model.NoteVersion, error) {
	//TODO implement me
	var v model.NoteVersion
	if err := r.db.WithContext(ctx).
		Where("id = ? AND note_id = ?", id, noteID).
		First(&v).Error; err != nil {
		return nil, err
	}
	return &v, nil
}

func (r *GormNoteRepo) ListNoteVersions(ctx context.Context, noteID, cursor int64, limit int) ([]*model.NoteVersion, int64, error) {
	//TODO implement me
	if limit <= 0 || limit > 50 {
		limit = 20
	}
	if cursor <= 0 {
		cursor = 1<<63 - 1
	}
	var list []*model.NoteVersion
	err := r.db.WithContext(ctx).
		Where("note_id = ? AND id < ?", noteID, cursor).
		Order("id DESC").
		Limit(limit).
		Find(&list).Error
	var next int64
	if len(list) > 0 {
		next = list[len(list)-1].ID
	}
	return list, next, err
}

func (r *GormNoteRepo) InsertNoteVersion(ctx context.Context, v *model.NoteVersion) error {
	//TODO implement me
	return r.db.WithContext(ctx).Create(v).Error
}

func (r *GormNoteRepo) BatchAddCounters(ctx context.Context, like, favorite, comment map[int64]int64) error {
	likeCase, favCase, comCase := "", "", ""
	ids := make([]int64, 0)
	seen := make(map[int64]struct{})

	appendCase := func(m map[int64]int64, dst *string) {
		for id, delta := range m {
			if delta == 0 {
				continue
			}
			if _, ok := seen[id]; !ok {
				seen[id] = struct{}{}
				ids = append(ids, id)
			}
			// CASE WHEN 子句之间不能有逗号：CASE id WHEN a THEN x WHEN b THEN y ELSE 0 END
			*dst += fmt.Sprintf(" WHEN %d THEN %d", id, delta) // 前导空格：WHEN 之间必须用空格分隔
		}
	}
	appendCase(like, &likeCase)
	appendCase(favorite, &favCase)
	appendCase(comment, &comCase)

	if likeCase == "" && favCase == "" && comCase == "" {
		return nil
	}

	updates := make([]string, 0, 3)
	if likeCase != "" {
		updates = append(updates, "like_count = like_count + CASE id "+likeCase+" ELSE 0 END")
	}
	if favCase != "" {
		updates = append(updates, "favorite_count = favorite_count + CASE id "+favCase+" ELSE 0 END")
	}
	if comCase != "" {
		// 评论数不允许减到负数（GREATEST 兜底，与旧逻辑一致）
		updates = append(updates, "comment_count = GREATEST(comment_count + CASE id "+comCase+" ELSE 0 END, 0)")
	}

	sql := "UPDATE notes SET " + strings.Join(updates, ", ") + " WHERE id IN ?"
	return r.db.WithContext(ctx).Exec(sql, ids).Error
}

func (r *GormNoteRepo) RecordRead(ctx context.Context, userID int64, noteID int64) error {
	return r.db.WithContext(ctx).
		Session(&gorm.Session{SkipDefaultTransaction: true}).
		Model(&model.NoteViewHistory{}).
		Clauses(clause.OnConflict{
			DoUpdates: clause.Assignments(map[string]any{
				"last_viewed_at": gorm.Expr(
					"GREATEST(last_viewed_at, UTC_TIMESTAMP(6))",
				),
			}),
		}).Create(map[string]any{
		"user_id":        userID,
		"note_id":        noteID,
		"last_viewed_at": gorm.Expr("UTC_TIMESTAMP(6)"),
	}).Error
}

func (r *GormNoteRepo) GetHistoryList(ctx context.Context, userID int64, before *model.FeedCursor, limit int) ([]model.NoteHistoryItem, error) {
	query := r.db.WithContext(ctx).
		Table("note_view_history AS h").
		Select("h.note_id, n.author_id, n.title, n.images, n.type, "+
			"TIMESTAMPDIFF(MICROSECOND, '1970-01-01 00:00:00', h.last_viewed_at) AS viewed_at_micros").
		Joins("JOIN notes n ON n.id = h.note_id").
		Where("h.user_id = ? AND n.status = ? AND n.ai_status IN ?", userID, model.NoteStatusPublished, model.PublicNoteAIStatuses()).
		Where("NOT EXISTS (SELECT 1 FROM blocks b WHERE b.user_id = ? AND b.blocked_id = n.author_id)", userID).
		Where("NOT EXISTS (SELECT 1 FROM blocks b WHERE b.user_id = n.author_id AND b.blocked_id = ?)", userID)

	if before != nil {
		viewedAt := before.PublishedAt.UTC().Format("2006-01-02 15:04:05.000000")
		query = query.Where(
			"(h.last_viewed_at < ?) OR "+
				"(h.last_viewed_at = ? AND h.note_id < ?)",
			viewedAt, viewedAt, before.ID,
		)
	}

	var items []model.NoteHistoryItem
	err := query.Order("h.last_viewed_at DESC, h.note_id DESC").
		Limit(limit).Find(&items).Error
	return items, err
}

func (r *GormNoteRepo) UpdateAIStatusAndPublishi(ctx context.Context, noteID int64, authorID int64, aistatus string, airesult *model.AiReviewResult) (bool, error) {
	if noteID <= 0 {
		return false, fmt.Errorf("note_id: %d is unauthorized", noteID)
	}
	if aistatus != model.NoteAIStatusPassed && aistatus != model.NoteAIStatusRejected && aistatus != model.NoteAIStatusDegraded {
		return false, errors.New("aistatus is unauthorized")
	}
	shouldPublish := aistatus == model.NoteAIStatusPassed || aistatus == model.NoteAIStatusDegraded
	if shouldPublish && airesult == nil {
		return false, errors.New("published/degraded note requires an AI enrichment result")
	}
	var tagsjson []byte
	if shouldPublish {
		var err error
		tagsjson, err = json.Marshal(airesult.Tags)
		if err != nil {
			return false, fmt.Errorf("marshal AI tags: %w", err)
		}
	}

	updated := false
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		updates := map[string]any{
			"ai_status": aistatus,
		}
		if airesult != nil && strings.TrimSpace(airesult.ContentHash) != "" {
			updates["content_hash"] = strings.TrimSpace(airesult.ContentHash)
		}
		if shouldPublish {
			updates["ai_tags"] = string(tagsjson)
			updates["ai_summary"] = airesult.Summary
			updates["ai_quality_score"] = airesult.QualityScore
		}

		res := tx.Model(model.Note{}).
			Where("id = ? AND status = ? AND ai_status = ?", noteID, model.NoteStatusPublished, model.NoteAIStatusPending).
			Updates(updates)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return nil
		}
		if shouldPublish {
			err := r.outbox.EnqueueTx(ctx, tx, events.NotePublished, events.Payload{
				NoteID:   noteID,
				AuthorID: authorID,
			})
			if err != nil {
				return err
			}
		}
		updated = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return updated, nil
}

func (r *GormNoteRepo) CreateAIWorkflowRun(ctx context.Context, run *model.AIWorkflowRun) error {
	if run == nil {
		return errors.New("ai workflow run is nil")
	}
	if run.NoteID <= 0 {
		return errors.New("invalid note_id")
	}
	traceID := strings.TrimSpace(run.TraceID)
	if traceID == "" {
		return errors.New("trace_id is empty")
	}

	row := *run
	row.TraceID = truncateRunes(traceID, 64)
	row.Status = truncateRunes(strings.TrimSpace(row.Status), 20)
	row.AuditRoute = truncateRunes(strings.TrimSpace(row.AuditRoute), 20)
	row.DegradeReason = truncateRunes(strings.TrimSpace(row.DegradeReason), 128)

	if err := r.db.WithContext(ctx).
		Clauses(clause.OnConflict{DoNothing: true}).
		Create(&row).Error; err != nil {
		return err
	}
	run.ID = row.ID
	return nil
}

func truncateRunes(s string, maxLen int) string {
	if runes := []rune(s); len(runes) > maxLen {
		return string(runes[:maxLen])
	}
	return s
}
