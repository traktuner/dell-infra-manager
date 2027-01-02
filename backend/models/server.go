package models

import "time"

type Server struct {
	ID          string    `db:"id"           json:"id"`
	Name        string    `db:"name"         json:"name"`
	Hostname    string    `db:"hostname"     json:"hostname"`
	Port        int       `db:"port"         json:"port"`
	Username    string    `db:"username"     json:"username"`
	Password    string    `db:"password"     json:"-"`
	TLSVerify   bool      `db:"tls_verify"   json:"tls_verify"`
	Tags        string    `db:"tags"         json:"tags"` // JSON array string
	VNCPassword *string   `db:"vnc_password" json:"-"`    // AES-256-GCM encrypted
	VNCPort     int       `db:"vnc_port"     json:"vnc_port"`
	CreatedAt   time.Time `db:"created_at"   json:"created_at"`
	UpdatedAt   time.Time `db:"updated_at"   json:"updated_at"`
}

type ServerSummary struct {
	ServerID    string     `db:"server_id"          json:"server_id"`
	SystemJSON  *string    `db:"system_json"        json:"system_json"`
	ThermalJSON *string    `db:"thermal_json"       json:"thermal_json"`
	PowerJSON   *string    `db:"power_json"         json:"power_json"`
	LastSeen    *time.Time `db:"last_seen"          json:"last_seen"`
	Status      string     `db:"status"             json:"status"`
}

// AddServerRequest is the incoming JSON for creating a server.
type AddServerRequest struct {
	Name      string `json:"name"       binding:"required"`
	Hostname  string `json:"hostname"   binding:"required"`
	Port      int    `json:"port" binding:"min=1,max=65535"`
	Username  string `json:"username"   binding:"required"`
	Password  string `json:"password"   binding:"required"`
	TLSVerify bool   `json:"tls_verify"`
	Tags      string `json:"tags"`
}

// UpdateServerRequest allows partial updates.
type UpdateServerRequest struct {
	Name      *string `json:"name"`
	Hostname  *string `json:"hostname"`
	Port      *int    `json:"port" binding:"omitempty,min=1,max=65535"`
	Username  *string `json:"username"`
	Password  *string `json:"password"`
	TLSVerify *bool   `json:"tls_verify"`
	Tags      *string `json:"tags"`
}
