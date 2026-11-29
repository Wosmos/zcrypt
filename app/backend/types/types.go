// Package types holds the request, response and storage types shared across the backend.
package types

import (
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"time"
)

// Role represents a user's authorization level.
type Role int

const (
	RoleUser  Role = iota + 1 // 1
	RoleAdmin                 // 2
)

var (
	roleToString = map[Role]string{RoleUser: "user", RoleAdmin: "admin"}
	stringToRole = map[string]Role{"user": RoleUser, "admin": RoleAdmin}
)

func (r Role) String() string               { return roleToString[r] }
func (r Role) IsValid() bool                { return r == RoleUser || r == RoleAdmin }
func (r Role) MarshalJSON() ([]byte, error) { return json.Marshal(r.String()) }

func (r *Role) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	v, ok := stringToRole[s]
	if !ok {
		return fmt.Errorf("invalid role: %q", s)
	}
	*r = v
	return nil
}

// Value implements driver.Valuer for DB writes.
func (r Role) Value() (driver.Value, error) { return r.String(), nil }

// Scan implements sql.Scanner for DB reads.
func (r *Role) Scan(src interface{}) error {
	s, ok := src.(string)
	if !ok {
		return fmt.Errorf("role: expected string, got %T", src)
	}
	v, ok := stringToRole[s]
	if !ok {
		return fmt.Errorf("role: invalid value %q", s)
	}
	*r = v
	return nil
}

func ParseRole(s string) (Role, bool) {
	r, ok := stringToRole[s]
	return r, ok
}

// FileMetadata represents a stored file in the local index.
type FileMetadata struct {
	ID             string    `json:"id"`
	UserID         string    `json:"user_id,omitempty"`
	OriginalName   string    `json:"original_name"`
	OriginalSize   int64     `json:"original_size"`
	CompressedSize int64     `json:"compressed_size"`
	EncryptedSize  int64     `json:"encrypted_size"`
	ChunkCount     int       `json:"chunk_count"`
	SHA256         string    `json:"sha256"`
	SHA256Scheme   string    `json:"sha256_scheme"` // 'plain' = SHA256(plaintext) (legacy); 'hmac_v1' = per-user keyed MAC
	Salt           []byte    `json:"-"`
	IV             []byte    `json:"-"`
	WrappedCEK     string    `json:"wrapped_cek,omitempty"` // base64 envelope-wrapped Content Encryption Key
	Status         string    `json:"status"`
	CreatedAt      time.Time `json:"created_at"`
	FolderID       *string   `json:"folder_id,omitempty"`       // parent folder; nil = root
	EncryptedName  string    `json:"encrypted_name"`            // client-side-encrypted (base64) name; opaque to server
	EncryptedStyle *string   `json:"encrypted_style,omitempty"` // client-side-encrypted (base64) icon/color style; opaque to server, nil = no custom style
	DeletedAt      *string   `json:"deleted_at,omitempty"`      // non-nil = in trash
	Platform       string    `json:"platform,omitempty"`        // storage platform of the file's chunks (telegram/github/…); display-only
	Health         string    `json:"health,omitempty"`          // ok | degraded (not confirmed durable, retryable) | damaged (missing on the platform)
}

// ChunkRef identifies a single chunk stored on a platform.
type ChunkRef struct {
	ChunkID    string `json:"chunk_id"`
	FileID     string `json:"file_id"`
	UserID     string `json:"user_id,omitempty"`
	Index      int    `json:"index"`
	Size       int64  `json:"size"`
	SHA256     string `json:"sha256"`
	Platform   string `json:"platform"`
	Account    string `json:"account"`
	Repo       string `json:"repo"`
	RemotePath string `json:"remote_path"`
	// PlannedRemotePath is the disguised path the sync worker intends to upload
	// this chunk to, persisted BEFORE the upload so a crash mid-upload never
	// strands an untrackable blob. Reused across retries so a re-sync overwrites
	// the same path instead of leaking a second blob. Empty until first planned.
	PlannedRemotePath string `json:"planned_remote_path,omitempty"`
	Compressed        bool   `json:"compressed"`
	SyncAttempts      int    `json:"sync_attempts,omitempty"`
	Committed         bool   `json:"-"`
}

// Chunk holds chunk data for upload/download.
type Chunk struct {
	Ref  ChunkRef
	Data []byte
}

// RepoInfo tracks a repository in the pool.
type RepoInfo struct {
	ID        string `json:"id"`
	UserID    string `json:"user_id,omitempty"`
	Platform  string `json:"platform"`
	Account   string `json:"account"`
	Name      string `json:"name"`
	URL       string `json:"url"`
	UsedBytes int64  `json:"used_bytes"`
	MaxBytes  int64  `json:"max_bytes"`
	Active    bool   `json:"active"`
}

// PlatformStatus reports connection health for a platform.
type PlatformStatus struct {
	Platform  string `json:"platform"`
	Account   string `json:"account,omitempty"`
	Connected bool   `json:"connected"`
	Username  string `json:"username,omitempty"`
	// Unreachable is true when a token exists but its adapter couldn't be
	// built (e.g. the platform API is blocked from the server); Error carries
	// the short reason.
	Unreachable bool   `json:"unreachable,omitempty"`
	Error       string `json:"error,omitempty"`
	TokenID     string `json:"token_id,omitempty"`
	IsGlobal    bool   `json:"is_global,omitempty"`
}

// ProgressEvent is sent to the frontend during operations.
type ProgressEvent struct {
	FileID         string `json:"file_id"`
	UserID         string `json:"user_id,omitempty"` // for per-user SSE filtering
	Stage          string `json:"stage"`
	Percent        int    `json:"percent"`
	BytesProcessed int64  `json:"bytes_processed"`
	TotalBytes     int64  `json:"total_bytes"`
}

// OperationResult is sent when an operation completes.
type OperationResult struct {
	Filename string `json:"filename"`
	Success  bool   `json:"success"`
	Error    string `json:"error,omitempty"`
}

// UploadSession tracks a chunked client-side encrypted upload.
type UploadSession struct {
	ID             string    `json:"id"`
	UserID         string    `json:"user_id"`
	FileID         string    `json:"file_id"`
	Filename       string    `json:"filename"`
	EncryptedName  string    `json:"encrypted_name"` // client-encrypted (base64) name; '' for legacy sessions
	OriginalSize   int64     `json:"original_size"`
	Salt           []byte    `json:"-"`
	SHA256         string    `json:"sha256"`
	SHA256Scheme   string    `json:"sha256_scheme"` // 'plain' (legacy) or 'hmac_v1'. See FileMetadata.SHA256Scheme
	ChunkCount     int       `json:"chunk_count"`
	ChunkSize      int64     `json:"chunk_size"` // plaintext chunk size the client slices with; 0 = unknown (legacy)
	Platform       string    `json:"platform"`
	Account        string    `json:"account"`
	RepoID         string    `json:"repo_id"`
	RepoURL        string    `json:"repo_url"`
	Mode           string    `json:"mode"`             // "relay" (default) or "byos-direct"
	Client         string    `json:"client,omitempty"` // X-Zcrypt-Client of the app that started the upload
	UploadedChunks int       `json:"uploaded_chunks"`
	Status         string    `json:"status"`
	CreatedAt      time.Time `json:"created_at"`
	ExpiresAt      time.Time `json:"expires_at"`
	// RelayReserve is the declared size reserved against the transfer allowance
	// at init; 0 for sessions whose bytes never pass through the server.
	RelayReserve int64 `json:"-"`
}

// UploadInitRequest is the JSON body for initiating a chunked upload.
type UploadInitRequest struct {
	Filename      string  `json:"filename"`
	EncryptedName string  `json:"encrypted_name,omitempty"` // client-encrypted (base64) name; when set, filename is left empty and the server never sees the plaintext
	OriginalSize  int64   `json:"original_size"`
	SHA256        string  `json:"sha256"`
	SHA256Scheme  string  `json:"sha256_scheme,omitempty"` // 'hmac_v1' from upgraded clients; empty/absent → stored as 'plain'
	Salt          string  `json:"salt"`                    // base64-encoded 32 bytes
	WrappedCEK    string  `json:"wrapped_cek"`             // base64 envelope-wrapped Content Encryption Key
	ChunkCount    int     `json:"chunk_count"`
	ChunkSize     int64   `json:"chunk_size,omitempty"` // plaintext chunk size the client slices with; enables cross-device resume
	Platform      string  `json:"platform,omitempty"`
	FolderID      *string `json:"folder_id,omitempty"` // optional target folder; nil/omitted = root. Ownership-validated server-side.
	// Mode selects the data plane: "" / "relay" (bytes transit the server) or
	// "byos-direct" (client pushes to its OWN platform with its OWN token; server
	// only records metadata). byos-direct requires a personal (non-global) token
	// for Platform and never uses the managed pool.
	Mode string `json:"mode,omitempty"`
}

// UploadCompleteRequest is the JSON body for finalizing a chunked upload. Both
// sizes are accepted for older clients and ignored: the server computes them
// from its own chunk records.
type UploadCompleteRequest struct {
	EncryptedSize  int64 `json:"encrypted_size"`
	CompressedSize int64 `json:"compressed_size"`
}

// User represents a registered user.
type User struct {
	ID            string `json:"id"`
	Email         string `json:"email"`
	Username      string `json:"username"`
	DisplayName   string `json:"display_name"`
	AvatarURL     string `json:"avatar_url"`
	HasAvatar     bool   `json:"has_avatar"`
	AvatarVersion string `json:"avatar_version"`
	PasswordHash  string `json:"-"`
	EmailVerified bool   `json:"email_verified"`
	TOTPSecret    string `json:"-"`
	TOTPEnabled   bool   `json:"totp_enabled"`
	Role          Role   `json:"role"`
	TokenVersion  int    `json:"-"`
	Plan          string `json:"plan"`
	StorageQuota  *int64 `json:"storage_quota,omitempty"`
	// OnboardedAt is nil until the user has seen onboarding. The client uses it
	// to decide whether to show that screen, which cannot be inferred from
	// connected storage: a shared global token makes every platform report
	// connected, so every new account looked finished.
	OnboardedAt *time.Time `json:"onboarded_at,omitempty"`
	// DeletionScheduledAt is set while a self-serve account deletion is pending.
	DeletionScheduledAt *time.Time `json:"deletion_scheduled_at,omitempty"`
	CreatedAt           time.Time  `json:"created_at"`
	UpdatedAt           time.Time  `json:"updated_at"`
}

// RefreshToken tracks a user's active refresh token.
type RefreshToken struct {
	ID        string
	UserID    string
	TokenHash string
	ExpiresAt time.Time
	CreatedAt time.Time
	IP        string
	UserAgent string
	Decoy     bool
	// SessionID groups every rotation of one sign-in; SessionStartedAt is when
	// that sign-in happened.
	SessionID        string
	SessionStartedAt time.Time
	Country          string
	Region           string
	City             string
	// Client is the X-Zcrypt-Client marker of the app that minted this token.
	Client string
}

// GeoLocation is where the edge in front of the backend placed a request.
// Every field may be empty.
type GeoLocation struct {
	Country string `json:"country"`
	Region  string `json:"region"`
	City    string `json:"city"`
}

// Session is one signed-in device as shown to its owner.
type Session struct {
	ID         string    `json:"id"`
	IP         string    `json:"ip"`
	UserAgent  string    `json:"user_agent"`
	StartedAt  time.Time `json:"started_at"`
	LastActive time.Time `json:"last_active"`
	ExpiresAt  time.Time `json:"expires_at"`
	Current    bool      `json:"current"`
}

// EmailToken is a one-time token for email verification, password reset, or magic link.
type EmailToken struct {
	ID        string
	UserID    string
	TokenHash string
	Kind      string // "verify", "reset", or "magic_link"
	ExpiresAt time.Time
}

// OAuthProvider represents a linked OAuth account.
type OAuthProvider struct {
	ID            string    `json:"id"`
	UserID        string    `json:"user_id"`
	Provider      string    `json:"provider"`    // "google" or "github"
	ProviderID    string    `json:"provider_id"` // unique ID from provider
	ProviderEmail string    `json:"provider_email"`
	CreatedAt     time.Time `json:"created_at"`
}

// AuditEvent represents a logged security or system event.
type AuditEvent struct {
	ID     string  `json:"id"`
	UserID *string `json:"user_id,omitempty"`
	// Username and TargetUsername are filled by the admin audit list only.
	Username       string                 `json:"username,omitempty"`
	TargetUsername string                 `json:"target_username,omitempty"`
	EventType      string                 `json:"event_type"`
	IP             string                 `json:"ip"`
	UserAgent      string                 `json:"user_agent"`
	Metadata       map[string]interface{} `json:"metadata"`
	CreatedAt      time.Time              `json:"created_at"`
}

// Manifest describes a file's chunk layout stored alongside chunks in the repo.
type Manifest struct {
	FileID       string     `json:"file_id"`
	OriginalName string     `json:"original_name"`
	OriginalSize int64      `json:"original_size"`
	SHA256       string     `json:"sha256"`
	ChunkCount   int        `json:"chunk_count"`
	Chunks       []ChunkRef `json:"chunks"`
	CreatedAt    time.Time  `json:"created_at"`
}

// PlatformTokenInfo holds metadata about a stored platform token (no secret data).
type PlatformTokenInfo struct {
	ID        string    `json:"id"`
	UserID    string    `json:"user_id"`
	Platform  string    `json:"platform"`
	Username  string    `json:"username"`
	IsGlobal  bool      `json:"is_global"`
	CreatedAt time.Time `json:"created_at"`
}

// PlatformTokenRow is the full DB row for a platform token including encrypted data.
type PlatformTokenRow struct {
	ID             string
	UserID         string
	Platform       string
	Username       string
	TokenEncrypted []byte
	TokenNonce     []byte
	IsGlobal       bool
	CreatedAt      time.Time
}

// AdminUser is a user with aggregate stats for admin views.
type AdminUser struct {
	User
	FileCount     int                 `json:"file_count"`
	TotalStorage  int64               `json:"total_size"`
	SignupCountry string              `json:"signup_country"`
	SignupRegion  string              `json:"signup_region"`
	SignupCity    string              `json:"signup_city"`
	LastCountry   string              `json:"last_country"`
	LastRegion    string              `json:"last_region"`
	LastCity      string              `json:"last_city"`
	LastIPPrefix  string              `json:"last_ip_prefix"`
	LastSeenAt    *time.Time          `json:"last_seen_at"`
	LastUserAgent string              `json:"last_user_agent"`
	LastDevice    string              `json:"last_device"`
	LastClient    string              `json:"last_client"`
	SessionCount  int                 `json:"session_count"`
	Platforms     []ConnectedPlatform `json:"platforms"`
	// Relay24hBytes is what the user moved through the server today and
	// yesterday (UTC), an approximation of the last 24 hours.
	Relay24hBytes int64 `json:"relay_24h_bytes"`
	// RelayMonthBytes is what the user moved through the server this UTC month.
	RelayMonthBytes int64 `json:"relay_month_bytes"`
	// HeavyRelay marks a user whose Relay24hBytes is over the alert threshold.
	HeavyRelay bool `json:"heavy_relay"`
}

// ConnectedPlatform is one storage account a user stores files on. Via is
// "web" for the user's own token saved on the server, "app" for the user's own
// account that the desktop or Android app uses directly (known only from the
// repos it registered), and "shared" for the admin's shared storage. Shared
// marks the admin's own token that is offered to every user.
type ConnectedPlatform struct {
	Platform    string     `json:"platform"`
	Account     string     `json:"account"`
	Via         string     `json:"via"`
	Shared      bool       `json:"shared"`
	ConnectedAt *time.Time `json:"connected_at"`
}

// QuotaInfo describes a user's storage quota status.
type QuotaInfo struct {
	UsedBytes            int64  `json:"used_bytes"`
	QuotaBytes           int64  `json:"quota_bytes"`
	HasPersonalKey       bool   `json:"has_personal_key"`
	IsUnlimited          bool   `json:"is_unlimited"`
	Plan                 string `json:"plan"`
	MaxConcurrentUploads int    `json:"max_concurrent_uploads"`
	MaxSpaceBatchFiles   int    `json:"max_space_batch_files"`
	MaxFileSize          int64  `json:"max_file_size"`
	CanUpload            bool   `json:"can_upload"`
	AllowsBYOB           bool   `json:"allows_byob"`
	// RelayUsedBytes is what the user moved through the server this UTC month.
	RelayUsedBytes int64 `json:"relay_used_bytes"`
	// RelayLimitBytes is the monthly allowance for transfers through the
	// server; 0 means unlimited.
	RelayLimitBytes int64 `json:"relay_limit_bytes"`
	// RelayMaxFileBytes is the largest file an upload through the server may
	// carry; 0 means unlimited.
	RelayMaxFileBytes int64 `json:"relay_max_file_bytes"`
	// RelayResetsAt is when the monthly allowance starts over.
	RelayResetsAt time.Time `json:"relay_resets_at"`
	// RelayDayUsedBytes is what the user moved through the server today (UTC).
	RelayDayUsedBytes int64 `json:"relay_day_used_bytes"`
	// RelayDayLimitBytes is the daily allowance; 0 means none.
	RelayDayLimitBytes int64 `json:"relay_day_limit_bytes"`
	// RelayDayResetsAt is the next UTC midnight.
	RelayDayResetsAt time.Time `json:"relay_day_resets_at"`
	// RelayReservedBytes is what in-flight server uploads still promise to send;
	// it already counts against both windows.
	RelayReservedBytes int64 `json:"relay_reserved_bytes"`
}

// Feedback represents user-submitted feedback.
type Feedback struct {
	ID        string    `json:"id"`
	UserID    string    `json:"user_id"`
	Rating    int       `json:"rating"`
	Message   string    `json:"message"`
	Context   string    `json:"context"`
	CreatedAt time.Time `json:"created_at"`
}

// FeedbackWithUser includes user info for admin views.
type FeedbackWithUser struct {
	Feedback
	Email    string `json:"email"`
	Username string `json:"username"`
}

// BugReport is an in-app bug report. The screenshot bytes are served through a
// separate admin endpoint and never embedded in list responses.
type BugReport struct {
	ID            string     `json:"id"`
	UserID        *string    `json:"user_id"`
	Email         string     `json:"email"`
	Username      string     `json:"username"`
	Description   string     `json:"description"`
	HasScreenshot bool       `json:"has_screenshot"`
	AppVersion    string     `json:"app_version"`
	Platform      string     `json:"platform"`
	Route         string     `json:"route"`
	UserAgent     string     `json:"user_agent"`
	Status        string     `json:"status"`
	Kind          string     `json:"kind"`
	ContactEmail  string     `json:"contact_email"`
	AdminReply    string     `json:"admin_reply"`
	RepliedAt     *time.Time `json:"replied_at"`
	CreatedAt     time.Time  `json:"created_at"`
}

// BugReply is the reporter's view of a report the team answered.
type BugReply struct {
	ID          string    `json:"id"`
	Kind        string    `json:"kind"`
	Description string    `json:"description"`
	Reply       string    `json:"reply"`
	Status      string    `json:"status"`
	Seen        bool      `json:"seen"`
	CreatedAt   time.Time `json:"created_at"`
	RepliedAt   time.Time `json:"replied_at"`
}

// Review is an in-app review. Email and Username are only filled for admin
// listings.
type Review struct {
	ID          string    `json:"id"`
	UserID      string    `json:"user_id"`
	Email       string    `json:"email,omitempty"`
	Username    string    `json:"username,omitempty"`
	Rating      int       `json:"rating"`
	Quote       string    `json:"quote"`
	DisplayName string    `json:"display_name"`
	PublicOK    bool      `json:"public_ok"`
	Status      string    `json:"status"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// PublicReview is the subset of a review safe to show on the website.
type PublicReview struct {
	DisplayName string `json:"display_name"`
	Rating      int    `json:"rating"`
	Quote       string `json:"quote"`
}

// PlanFeature describes a single feature line in a plan's marketing display.
type PlanFeature struct {
	Text     string `json:"text"`
	Included bool   `json:"included"`
}

// PlanConfig describes a single pricing plan's limits and marketing content.
type PlanConfig struct {
	ID                   string        `json:"id"`
	Name                 string        `json:"name"`
	MonthlyPrice         float64       `json:"monthly_price"`
	AnnualPrice          float64       `json:"annual_price"`
	Description          string        `json:"description"`
	StorageBytes         int64         `json:"storage_bytes"`
	MaxFileBytes         int64         `json:"max_file_bytes"`
	MaxConcurrentUploads int           `json:"max_concurrent_uploads"`
	MaxSpaceBatchFiles   int           `json:"max_space_batch_files"`
	StorageDisplay       string        `json:"storage_display"`
	MaxFileDisplay       string        `json:"max_file_display"`
	ConcurrentDisplay    string        `json:"concurrent_display"`
	Features             []PlanFeature `json:"features"`
	Highlight            bool          `json:"highlight"`
	Badge                *string       `json:"badge"`
	Icon                 *string       `json:"icon"`
	SocialProof          *string       `json:"social_proof"`
	SortOrder            int           `json:"sort_order"`
	AllowsBYOB           bool          `json:"allows_byob"`
}

// DefaultMaxSpaceBatchFiles is the per-request Space batch size assumed when a
// stored plan predates the max_space_batch_files field.
const DefaultMaxSpaceBatchFiles = 200

// UnmarshalJSON defaults MaxSpaceBatchFiles for stored plan configs that were
// saved before the field existed (0 is a real value meaning unlimited).
func (p *PlanConfig) UnmarshalJSON(data []byte) error {
	type alias PlanConfig
	a := alias{MaxSpaceBatchFiles: DefaultMaxSpaceBatchFiles}
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	*p = PlanConfig(a)
	return nil
}

// PlanConfigs wraps all plan configurations.
type PlanConfigs struct {
	Plans []PlanConfig `json:"plans"`
}

// ShareLink represents a shareable link for a file.
type ShareLink struct {
	ID            string     `json:"id"`
	FileID        string     `json:"file_id"`
	UserID        string     `json:"user_id"`
	Token         string     `json:"token"`
	PasswordHash  string     `json:"-"`
	WrappedCEK    string     `json:"wrapped_cek,omitempty"` // file CEK wrapped under the share key (base64)
	EncName       string     `json:"-"`                     // file name sealed (enc1:) under the share key
	HasPassword   bool       `json:"has_password"`
	ExpiresAt     *time.Time `json:"expires_at,omitempty"`
	MaxDownloads  int        `json:"max_downloads"`
	DownloadCount int        `json:"download_count"`
	Revoked       bool       `json:"revoked"`
	CreatedAt     time.Time  `json:"created_at"`
}

// FolderShareFileInput is one file's CEK re-wrapped under the folder-share key,
// supplied by the client when creating a public folder link. Opaque to the server.
type FolderShareFileInput struct {
	FileID     string `json:"file_id"`
	WrappedCEK string `json:"wrapped_cek"`
	EncName    string `json:"name,omitempty"` // file name sealed (enc1:) under the folder-share key
}

// CreateFolderShareRequest is the JSON body for creating a public folder link.
// The folder-share key lives only in the URL fragment; the server stores just
// the per-file wrapped CEKs. `name` is a plaintext display label the sharer
// opts to reveal (folder names are otherwise E2E-encrypted).
type CreateFolderShareRequest struct {
	FolderID     string                 `json:"folder_id"`
	Name         string                 `json:"name"`
	Files        []FolderShareFileInput `json:"files"`
	Password     string                 `json:"password,omitempty"`
	ExpiresHours int                    `json:"expires_in_hours,omitempty"`
	MaxDownloads int                    `json:"max_downloads,omitempty"`
}

// FolderShare is a public folder link (mirrors ShareLink, for a whole folder).
type FolderShare struct {
	ID            string     `json:"id"`
	FolderID      *string    `json:"folder_id,omitempty"`
	UserID        string     `json:"user_id"`
	Name          string     `json:"name"`
	Token         string     `json:"token"`
	PasswordHash  string     `json:"-"`
	HasPassword   bool       `json:"has_password"`
	ExpiresAt     *time.Time `json:"expires_at,omitempty"`
	MaxDownloads  int        `json:"max_downloads"`
	DownloadCount int        `json:"download_count"`
	Revoked       bool       `json:"revoked"`
	CreatedAt     time.Time  `json:"created_at"`
	FileCount     int        `json:"file_count"`
}

// FolderShareFile is a file carried by a folder share, joined with display meta
// for the public listing. WrappedCEK is the file CEK under the folder-share key.
type FolderShareFile struct {
	FileID     string `json:"file_id"`
	WrappedCEK string `json:"wrapped_cek,omitempty"`
	Name       string `json:"name,omitempty"`
	Size       int64  `json:"size,omitempty"`
	ChunkCount int    `json:"chunk_count,omitempty"`
}

// SystemStats holds system-wide aggregate statistics.
type SystemStats struct {
	TotalUsers        int   `json:"total_users"`
	TotalFiles        int   `json:"total_files"`
	TotalStorageBytes int64 `json:"total_size"`
	TotalRepos        int   `json:"total_repos"`
	DegradedFiles     int   `json:"degraded_files"`
	DamagedFiles      int   `json:"damaged_files"`
	StuckChunks       int   `json:"stuck_chunks"`
}

// SendTransfer represents an anonymous encrypted file transfer.
type SendTransfer struct {
	ID            string    `json:"id"`
	Token         string    `json:"token"`
	OriginalName  string    `json:"original_name"`
	OriginalSize  int64     `json:"original_size"`
	EncryptedSize int64     `json:"encrypted_size"`
	ChunkCount    int       `json:"chunk_count"`
	SHA256        string    `json:"sha256"`
	Salt          []byte    `json:"-"`
	Status        string    `json:"status"`
	BurnAfterRead bool      `json:"burn_after_read"`
	MaxDownloads  int       `json:"max_downloads"`
	DownloadCount int       `json:"download_count"`
	ExpiresAt     time.Time `json:"expires_at"`
	SenderIP      string    `json:"-"`
	UserID        string    `json:"-"`
	CreatedAt     time.Time `json:"created_at"`
}

// SendChunk identifies a chunk belonging to an anonymous send transfer.
type SendChunk struct {
	ID         string `json:"id"`
	TransferID string `json:"transfer_id"`
	Index      int    `json:"index"`
	Size       int64  `json:"size"`
	SHA256     string `json:"sha256"`
	Platform   string `json:"platform"`
	Account    string `json:"account"`
	Repo       string `json:"repo"`
	RemotePath string `json:"remote_path"`
	Compressed bool   `json:"compressed"`
}

// SendInitRequest is the JSON body for initiating an anonymous send.
type SendInitRequest struct {
	Filename      string `json:"filename"`
	OriginalSize  int64  `json:"original_size"`
	SHA256        string `json:"sha256"`
	Salt          string `json:"salt"`
	ChunkCount    int    `json:"chunk_count"`
	BurnAfterRead bool   `json:"burn_after_read"`
	ExpiresHours  int    `json:"expires_hours"`
}

// Pad represents an encrypted text pad.
type Pad struct {
	ID            string    `json:"id"`
	Token         string    `json:"token"`
	EncryptedBlob []byte    `json:"-"`
	ContentSize   int       `json:"content_size"`
	BurnAfterRead bool      `json:"burn_after_read"`
	ViewCount     int       `json:"view_count"`
	ExpiresAt     time.Time `json:"expires_at"`
	CreatorIP     string    `json:"-"`
	CreatedAt     time.Time `json:"created_at"`
}

// PadCreateRequest is the JSON body for creating an encrypted pad.
type PadCreateRequest struct {
	EncryptedBlob string `json:"encrypted_blob"` // base64-encoded
	ContentSize   int    `json:"content_size"`
	BurnAfterRead bool   `json:"burn_after_read"`
	ExpiresHours  int    `json:"expires_hours"`
}

// ClipboardItem represents an encrypted clipboard entry for cross-device sync.
type ClipboardItem struct {
	ID            string    `json:"id"`
	UserID        string    `json:"user_id"`
	ContentType   string    `json:"content_type"` // "text", "image", "link"
	EncryptedBlob []byte    `json:"-"`
	ContentSize   int       `json:"content_size"`
	CreatedAt     time.Time `json:"created_at"`
}

// ClipboardPushRequest is the JSON body for pushing a clipboard item.
type ClipboardPushRequest struct {
	ContentType   string `json:"content_type"`
	EncryptedBlob string `json:"encrypted_blob"` // base64-encoded
	ContentSize   int    `json:"content_size"`
}

// SyncFolder represents a folder registered for selective sync.
type SyncFolder struct {
	ID         string     `json:"id"`
	UserID     string     `json:"user_id"`
	FolderPath string     `json:"folder_path"`
	Label      string     `json:"label"`
	DeviceName string     `json:"device_name"`
	Enabled    bool       `json:"enabled"`
	LastSynced *time.Time `json:"last_synced,omitempty"`
	FileCount  int        `json:"file_count"`
	TotalSize  int64      `json:"total_size"`
	CreatedAt  time.Time  `json:"created_at"`
	UpdatedAt  time.Time  `json:"updated_at"`
}

// SyncFolderRequest is the JSON body for creating/updating a sync folder.
type SyncFolderRequest struct {
	FolderPath string `json:"folder_path"`
	Label      string `json:"label"`
	DeviceName string `json:"device_name"`
	Enabled    *bool  `json:"enabled,omitempty"`
}

// DecoyVault represents a plausible deniability decoy vault config.
type DecoyVault struct {
	ID                string    `json:"id"`
	UserID            string    `json:"user_id"`
	DecoyPasswordHash string    `json:"-"`
	Enabled           bool      `json:"enabled"`
	CreatedAt         time.Time `json:"created_at"`
}

// DecoyFile represents a fake file shown in the decoy vault.
type DecoyFile struct {
	ID        string    `json:"id"`
	UserID    string    `json:"user_id"`
	Name      string    `json:"original_name"`
	Size      int64     `json:"original_size"`
	CreatedAt time.Time `json:"created_at"`
}

// DecoySetupRequest is the JSON body for configuring a decoy vault.
type DecoySetupRequest struct {
	DecoyPassword string `json:"decoy_password"`
	Enabled       *bool  `json:"enabled,omitempty"`
	// Password and Code re-confirm the account owner: the current password
	// (when the account has one) and a fresh 2FA code (when 2FA is on).
	Password string `json:"password"`
	Code     string `json:"code"`
}

// DecoyFileRequest is the JSON body for adding a decoy file.
type DecoyFileRequest struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
}

// DeadManSwitch represents a dead man's switch configuration.
type DeadManSwitch struct {
	ID           string     `json:"id"`
	UserID       string     `json:"user_id"`
	ContactEmail string     `json:"contact_email"`
	ContactName  string     `json:"contact_name"`
	TimeoutDays  int        `json:"timeout_days"`
	Message      string     `json:"message"`
	IncludeFiles bool       `json:"include_files"`
	Enabled      bool       `json:"enabled"`
	LastCheckin  time.Time  `json:"last_checkin"`
	Triggered    bool       `json:"triggered"`
	TriggeredAt  *time.Time `json:"triggered_at,omitempty"`
	CreatedAt    time.Time  `json:"created_at"`
}

// DeadManSwitchRequest is the JSON body for configuring a dead man's switch.
type DeadManSwitchRequest struct {
	ContactEmail string `json:"contact_email"`
	ContactName  string `json:"contact_name"`
	TimeoutDays  int    `json:"timeout_days"`
	Message      string `json:"message"`
	IncludeFiles bool   `json:"include_files"`
	Enabled      *bool  `json:"enabled,omitempty"`
}

// ExpiringVault represents a vault with an auto-destruction date.
type ExpiringVault struct {
	ID          string    `json:"id"`
	UserID      string    `json:"user_id"`
	Name        string    `json:"name"`
	Description string    `json:"description"`
	ExpiresAt   time.Time `json:"expires_at"`
	Expired     bool      `json:"expired"`
	FileIDs     []string  `json:"file_ids"`
	CreatedAt   time.Time `json:"created_at"`
}

// ExpiringVaultRequest is the JSON body for creating an expiring vault.
type ExpiringVaultRequest struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	ExpiresAt   string   `json:"expires_at"` // ISO 8601
	FileIDs     []string `json:"file_ids"`
}

// Note represents an encrypted markdown note.
type Note struct {
	ID             string    `json:"id"`
	UserID         string    `json:"user_id"`
	EncryptedTitle []byte    `json:"encrypted_title"` // base64 over JSON
	EncryptedBody  []byte    `json:"encrypted_body"`  // base64 over JSON
	ContentSize    int       `json:"content_size"`
	Tags           []string  `json:"tags"`
	Pinned         bool      `json:"pinned"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// NoteRequest is the JSON body for creating/updating a note.
type NoteRequest struct {
	EncryptedTitle string   `json:"encrypted_title"` // base64
	EncryptedBody  string   `json:"encrypted_body"`  // base64
	ContentSize    int      `json:"content_size"`
	Tags           []string `json:"tags"`
	Pinned         *bool    `json:"pinned,omitempty"`
}

// Folder represents a (possibly nested) folder in a user's library.
type Folder struct {
	ID             string  `json:"id"`
	UserID         string  `json:"user_id"`
	ParentID       *string `json:"parent_id,omitempty"` // nil = root
	EncryptedName  string  `json:"encrypted_name"`      // client-side-encrypted (base64); opaque to server
	CreatedAt      string  `json:"created_at"`
	DeletedAt      *string `json:"deleted_at,omitempty"`      // non-nil = in trash
	PwSalt         *string `json:"pw_salt,omitempty"`         // nil = unprotected; opaque base64, server never derives keys
	PwVerifier     *string `json:"pw_verifier,omitempty"`     // opaque base64 verifier; client-only password check
	EncryptedStyle *string `json:"encrypted_style,omitempty"` // client-side-encrypted (base64) icon/color style; opaque to server, nil = no custom style
}

// FolderRequest is the JSON body for creating a folder.
type FolderRequest struct {
	EncryptedName string  `json:"encrypted_name"`
	ParentID      *string `json:"parent_id"`
}

// FolderMoveRequest is the JSON body for moving a folder. ParentID null = move to root.
type FolderMoveRequest struct {
	ParentID *string `json:"parent_id"`
}

// FileMoveRequest is the JSON body for moving a file. FolderID null = move to root.
type FileMoveRequest struct {
	FolderID   *string `json:"folder_id"`
	Salt       string  `json:"salt,omitempty"`
	WrappedCEK string  `json:"wrapped_cek,omitempty"`
}

// FolderPasswordRequest is the JSON body for setting/replacing a folder password.
// Both fields are opaque client-computed base64 blobs; the server stores them verbatim
// and never derives, sees, or logs the underlying folder password or any key.
type FolderPasswordRequest struct {
	PwSalt     string           `json:"pw_salt"`
	PwVerifier string           `json:"pw_verifier"`
	Rekeys     []FileRekeyEntry `json:"rekeys,omitempty"`
}

// FolderUnprotectRequest is the optional JSON body for removing a folder
// password: the folder's files re-keyed back to the vault passphrase, applied in
// the same transaction as the protection removal.
type FolderUnprotectRequest struct {
	Rekeys []FileRekeyEntry `json:"rekeys,omitempty"`
}

// FileRekeyEntry is one file's new envelope inside a bulk folder (un)protect.
type FileRekeyEntry struct {
	FileID     string `json:"file_id"`
	Salt       string `json:"salt"`
	WrappedCEK string `json:"wrapped_cek"`
}

// FileRekeyRequest is the JSON body for re-keying a single file when it crosses a
// protection boundary. Salt is base64 (decoded to 32 raw bytes server-side); WrappedCEK
// is the opaque base64 envelope. The server updates only these two columns and never sees keys.
type FileRekeyRequest struct {
	Salt       string `json:"salt"`
	WrappedCEK string `json:"wrapped_cek"`
}

// IntegritySnapshot represents a file hash snapshot for integrity monitoring.
type IntegritySnapshot struct {
	ID        string    `json:"id"`
	UserID    string    `json:"user_id"`
	FileID    string    `json:"file_id"`
	FileName  string    `json:"file_name"`
	SHA256    string    `json:"sha256"`
	Size      int64     `json:"size"`
	Status    string    `json:"status"` // ok, changed, missing
	CheckedAt time.Time `json:"checked_at"`
	CreatedAt time.Time `json:"created_at"`
}

// VaultSnapshot represents a point-in-time snapshot of the user's vault.
type VaultSnapshot struct {
	ID        string    `json:"id"`
	UserID    string    `json:"user_id"`
	Label     string    `json:"label"`
	FileCount int       `json:"file_count"`
	TotalSize int64     `json:"total_size"`
	FileIDs   []string  `json:"file_ids"`
	CreatedAt time.Time `json:"created_at"`
}

// VaultSnapshotRequest is the JSON body for creating a vault snapshot.
type VaultSnapshotRequest struct {
	Label string `json:"label"`
}

// SharedVault represents a shared encrypted folder.
// WrappedSpaceKey/Role carry the CALLER's own membership grant on list/get: the
// space's symmetric key sealed to the caller's public key (base64), which the
// client unwraps with its private key to decrypt the space's files.
type SharedVault struct {
	ID              string    `json:"id"`
	Name            string    `json:"name"`
	OwnerID         string    `json:"owner_id"`
	Description     string    `json:"description"`
	FileIDs         []string  `json:"file_ids"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
	WrappedSpaceKey string    `json:"wrapped_space_key,omitempty"`
	Role            string    `json:"role,omitempty"`
	// Optional size cap in bytes (sum of shared files' original sizes). 0 = no limit.
	SizeLimitBytes int64 `json:"size_limit_bytes"`
	// NeedsRotation is true after a member removal until the key is rotated.
	NeedsRotation bool `json:"needs_rotation"`
	// KeyGeneration counts key rotations; writes under the space key echo it.
	KeyGeneration int `json:"key_generation"`
	// Card stats, populated by the list endpoint.
	MemberCount   int                  `json:"member_count"`
	FileCount     int                  `json:"file_count"`
	UsedBytes     int64                `json:"used_bytes"`
	MemberPreview []SharedVaultPreview `json:"member_preview,omitempty"`
}

// SharedVaultPreview is the minimal member identity shown in a card's avatar stack.
type SharedVaultPreview struct {
	UserID        string `json:"user_id"`
	Username      string `json:"username"`
	HasAvatar     bool   `json:"has_avatar"`
	AvatarVersion string `json:"avatar_version"`
}

// SharedVaultUpdateRequest renames or re-limits a space. Nil fields are unchanged.
type SharedVaultUpdateRequest struct {
	Name           *string `json:"name"`
	Description    *string `json:"description"`
	SizeLimitBytes *int64  `json:"size_limit_bytes"`
}

// SharedVaultRoleRequest changes an existing member's role.
type SharedVaultRoleRequest struct {
	Role string `json:"role"`
}

// SharedVaultMember represents a member of a shared vault. WrappedSpaceKey is
// the space key sealed to THIS member's public key (opaque to the server).
type SharedVaultMember struct {
	ID              string    `json:"id"`
	VaultID         string    `json:"vault_id"`
	UserID          string    `json:"user_id"`
	Username        string    `json:"username,omitempty"`
	Email           string    `json:"email,omitempty"`
	Role            string    `json:"role"`   // viewer, editor, admin
	Status          string    `json:"status"` // active, pending (invited; no key hand-off yet)
	InvitedBy       string    `json:"invited_by,omitempty"`
	JoinedAt        time.Time `json:"joined_at"`
	WrappedSpaceKey string    `json:"wrapped_space_key,omitempty"`
	// Fingerprint of this member's published public key, for out-of-band
	// verification against a server that might swap keys (MITM). Empty if the
	// member hasn't set up their keypair yet.
	Fingerprint string `json:"fingerprint,omitempty"`
	// PublicKey is the member's published public key (base64) so clients can
	// derive the fingerprint themselves instead of trusting the server's.
	PublicKey     string `json:"public_key,omitempty"`
	HasAvatar     bool   `json:"has_avatar"`
	AvatarVersion string `json:"avatar_version"`
}

// SharedVaultRequest is the JSON body for creating a shared vault. The owner
// generates the space key client-side and seals it to their own public key.
type SharedVaultRequest struct {
	Name            string   `json:"name"`
	Description     string   `json:"description"`
	FileIDs         []string `json:"file_ids"`
	WrappedSpaceKey string   `json:"wrapped_space_key"`
	SizeLimitBytes  int64    `json:"size_limit_bytes"`
}

// SharedVaultDetail includes vault info plus members and shared files (each with
// its space-wrapped CEK, which any member unwraps with the space key).
type SharedVaultDetail struct {
	SharedVault
	Members []SharedVaultMember `json:"members"`
	Files   []SharedVaultFile   `json:"files"`
}

// SharedVaultAddMemberRequest is the JSON body for adding a member. The caller
// (an admin) seals the space key to the target's public key and sends it here.
type SharedVaultAddMemberRequest struct {
	Email           string `json:"email"`
	Role            string `json:"role"` // viewer, editor, admin
	WrappedSpaceKey string `json:"wrapped_space_key"`
	// KeyGeneration of the sealed key; 0 skips the check (older clients).
	KeyGeneration int `json:"key_generation,omitempty"`
}

// SharedVaultFile is a file shared into a space, carrying its CEK re-wrapped
// under the space key. WrappedCEK is opaque base64 the server cannot open.
// Name/Size are joined from the owner's file row for member display (members
// can't query the owner-scoped files table directly).
type SharedVaultFile struct {
	VaultID     string    `json:"vault_id,omitempty"`
	FileID      string    `json:"file_id"`
	WrappedCEK  string    `json:"wrapped_cek"`
	WrappedName string    `json:"wrapped_name,omitempty"` // file name sealed under the space key (base64, opaque)
	Name        string    `json:"name,omitempty"`
	Size        int64     `json:"size,omitempty"`
	AddedAt     time.Time `json:"added_at"`
}

// SharedVaultAddFileRequest is the JSON body for adding a file to a space. The
// caller (owner/editor) unwraps the file CEK with their vault key, re-wraps it
// under the space key, and sends the opaque envelope here. WrappedName is the
// file name encrypted under the same space key so members can display it.
type SharedVaultAddFileRequest struct {
	FileID      string `json:"file_id"`
	WrappedCEK  string `json:"wrapped_cek"`
	WrappedName string `json:"wrapped_name"`
	// KeyGeneration of the space key used; 0 skips the check (older clients).
	KeyGeneration int `json:"key_generation,omitempty"`
}

// SharedVaultAddFilesRequest is the JSON body for adding many files to a space
// in one call; each entry mirrors SharedVaultAddFileRequest.
type SharedVaultAddFilesRequest struct {
	Files         []SharedVaultAddFileRequest `json:"files"`
	KeyGeneration int                         `json:"key_generation,omitempty"`
}

// SharedVaultAddFilesResult reports a batch add.
type SharedVaultAddFilesResult struct {
	Added    int                     `json:"added"`
	Skipped  []string                `json:"skipped"`
	Rejected []SharedVaultFileReject `json:"rejected"`
}

// SharedVaultFileReject names a file a batch add refused and why.
type SharedVaultFileReject struct {
	FileID string `json:"file_id"`
	Reason string `json:"reason"`
}

// SpaceFileGrant is the server-side authorization result for a member reading a
// shared file: it proves the caller is a member of a space containing the file
// and carries the space-wrapped CEK plus the owner's id (used to route chunk +
// storage-backend resolution through the owner without loosening owner scoping).
type SpaceFileGrant struct {
	OwnerID    string
	WrappedCEK string
}

// MemberKeyGrant / FileKeyWrap carry re-wrapped keys during a space-key rotation.
// Both values are opaque base64 the server cannot open.
type MemberKeyGrant struct {
	UserID          string `json:"user_id"`
	WrappedSpaceKey string `json:"wrapped_space_key"`
}

type FileKeyWrap struct {
	FileID      string `json:"file_id"`
	WrappedCEK  string `json:"wrapped_cek"`
	WrappedName string `json:"wrapped_name"` // file name re-sealed under the new space key (base64, opaque)
}

// SharedVaultRotateRequest re-keys a space after a membership change: a fresh
// space key is sealed to each REMAINING member's public key, and every shared
// file's CEK is re-wrapped under the new space key. A removed member is simply
// absent from Members, so they get no grant for the new key and, because the
// files are re-wrapped: any copy of the old key they kept becomes useless.
type SharedVaultRotateRequest struct {
	Members []MemberKeyGrant `json:"members"`
	Files   []FileKeyWrap    `json:"files"`
	// Name and Description are re-sealed under the new key by the client;
	// without them a sealed name would stay locked under the discarded key.
	Name        *string `json:"name,omitempty"`
	Description *string `json:"description,omitempty"`
	// KeyGeneration the client rotated from; 0 skips the check (older clients).
	KeyGeneration int `json:"key_generation,omitempty"`
}

// OfflinePin represents a file pinned for offline access.
type OfflinePin struct {
	ID       string    `json:"id"`
	UserID   string    `json:"user_id"`
	FileID   string    `json:"file_id"`
	DeviceID string    `json:"device_id"`
	PinnedAt time.Time `json:"pinned_at"`
}

// OfflinePinRequest is the JSON body for pinning a file.
type OfflinePinRequest struct {
	FileID   string `json:"file_id"`
	DeviceID string `json:"device_id"`
}

// DevicePreference is a per-device UI preference: color theme + light/dark mode.
// Saved is false when no row exists yet (the other fields are then defaults),
// letting the client tell "server has a choice" from "first sync on this device".
type DevicePreference struct {
	DeviceID    string `json:"device_id"`
	ColorTheme  string `json:"color_theme"`
	Mode        string `json:"mode"`
	CustomTheme string `json:"custom_theme"`
	// Sync is true when this device follows the account-wide theme.
	Sync      bool      `json:"sync"`
	UpdatedAt time.Time `json:"updated_at"`
	Saved     bool      `json:"saved"`
}

// DevicePreferenceRequest is the JSON body for saving a device preference.
type DevicePreferenceRequest struct {
	DeviceID   string `json:"device_id"`
	ColorTheme string `json:"color_theme"`
	Mode       string `json:"mode"`
	// CustomTheme is left unchanged when absent, so older clients never wipe it.
	CustomTheme *string `json:"custom_theme"`
	// Sync defaults to true when absent: the device follows the account theme.
	Sync *bool `json:"sync"`
	// Join turns sync on by adopting the account theme when one exists,
	// instead of overwriting it with this device's look.
	Join bool `json:"join"`
}

// UserKey is a user's X25519 keypair record for zero-knowledge sharing. The
// private key is only ever present as client-encrypted ciphertext
// (WrappedPrivateKey); the server cannot decrypt it.
type UserKey struct {
	UserID            string    `json:"user_id"`
	PublicKey         string    `json:"public_key"`
	WrappedPrivateKey string    `json:"wrapped_private_key"`
	KDFSalt           string    `json:"kdf_salt"`
	Fingerprint       string    `json:"fingerprint"`
	WrappedMasterKey  string    `json:"wrapped_master_key"`
	MasterKeyWrites   bool      `json:"master_key_writes"`
	UpdatedAt         time.Time `json:"updated_at"`
	// RecoveryKitSet reports whether a recovery kit blob is stored; the blob
	// itself is only served by GET /api/keys/recovery.
	RecoveryKitSet       bool       `json:"recovery_kit_set"`
	RecoveryKitCreatedAt *time.Time `json:"recovery_kit_created_at,omitempty"`
}

// RecoveryKit is the opaque recovery blob and when it was stored.
type RecoveryKit struct {
	Blob      string    `json:"blob"`
	CreatedAt time.Time `json:"created_at"`
}

// PublicKey is the shareable, non-secret subset of a UserKey (what other users
// fetch to wrap a space key to this user). Never includes the wrapped private key.
type PublicKey struct {
	UserID      string `json:"user_id"`
	PublicKey   string `json:"public_key"`
	Fingerprint string `json:"fingerprint"`
}

// PublishKeyRequest is the JSON body for publishing/rotating a keypair. All
// fields are produced client-side; the server stores them verbatim.
type PublishKeyRequest struct {
	PublicKey         string `json:"public_key"`
	WrappedPrivateKey string `json:"wrapped_private_key"`
	KDFSalt           string `json:"kdf_salt"`
	Fingerprint       string `json:"fingerprint"`
	// CurrentFingerprint is required to replace an existing keypair and must
	// equal the stored fingerprint; a first publish leaves it empty.
	CurrentFingerprint string `json:"current_fingerprint,omitempty"`
}

// EmailRecipient is a user an announcement will be sent to.
type EmailRecipient struct {
	ID    string `json:"id"`
	Email string `json:"email"`
}

// EmailCampaign is one admin announcement send and its delivery counts.
type EmailCampaign struct {
	ID             string     `json:"id"`
	Subject        string     `json:"subject"`
	Body           string     `json:"body"`
	Audience       string     `json:"audience"`
	RecipientCount int        `json:"recipient_count"`
	SentCount      int        `json:"sent_count"`
	FailedCount    int        `json:"failed_count"`
	CreatedBy      *string    `json:"created_by,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
	FinishedAt     *time.Time `json:"finished_at,omitempty"`
}
