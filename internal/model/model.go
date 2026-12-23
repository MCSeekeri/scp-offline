package model

import "time"

const (
	KindPage  = "page"
	KindFrame = "frame"
	KindImage = "image"
	KindVideo = "video"
	KindAudio = "audio"
	KindCSS   = "css"
	KindJS    = "js"
	KindFont  = "font"
	KindAsset = "asset"
)

const (
	StatusPending = "pending"
	StatusDone    = "done"
	StatusFailed  = "failed"
	StatusSkipped = "skipped"
)

// Item is the persistent crawl state for one URL.
type Item struct {
	URL         string    `json:"url"`
	Kind        string    `json:"kind"`
	Status      string    `json:"status"`
	Attempts    int       `json:"attempts,omitempty"`
	HTTPStatus  int       `json:"http_status,omitempty"`
	ContentType string    `json:"content_type,omitempty"`
	Size        int64     `json:"size,omitempty"`
	SHA256      string    `json:"sha256,omitempty"`
	Referer     string    `json:"referer,omitempty"`
	Depth       int       `json:"depth,omitempty"`
	Error       string    `json:"error,omitempty"`
	UpdatedAt   time.Time `json:"updated_at"`
}
