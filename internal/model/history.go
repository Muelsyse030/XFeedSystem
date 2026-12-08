package model

import "time"

type NoteViewHistory struct {
	UserID       int64     `gorm:"primaryKey;autoIncrement:false;index:idx_history_user_recent,priority:1"`
	NoteID       int64     `gorm:"primaryKey;autoIncrement:false;index:idx_history_user_recent,priority:3,sort:desc;index:idx_history_note"`
	LastViewedAt time.Time `gorm:"type:datetime(6);not null;index:idx_history_user_recent,priority:2,sort:desc"`

	User *User `gorm:"foreignKey:UserID;references:ID;constraint:fk_history_user,OnDelete:CASCADE" json:"-"`
	Note *Note `gorm:"foreignKey:NoteID;references:ID;constraint:fk_history_note,OnDelete:CASCADE" json:"-"`
}

type NoteHistoryItem struct {
	NoteID         int64
	AuthorID       int64
	Title          string
	Images         string
	Type           int8
	ViewedAtMicros int64
}

func (NoteViewHistory) TableName() string {
	return "note_view_history"
}
