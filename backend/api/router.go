package api

import (
	"errors"
	"io/fs"
	"net/http"

	"github.com/dell-infra-manager/backend/config"
	"github.com/dell-infra-manager/backend/notifier"
	"github.com/gin-gonic/gin"
	"github.com/jmoiron/sqlx"
)

func NewRouter(db *sqlx.DB, hub *Hub, cfg *config.Config, n *notifier.Notifier, staticFiles fs.FS) (*gin.Engine, error) {
	router, _, err := newRouter(db, hub, cfg, n, staticFiles, nil)
	return router, err
}

func newRouter(db *sqlx.DB, hub *Hub, cfg *config.Config, n *notifier.Notifier, staticFiles fs.FS, transport http.RoundTripper) (*gin.Engine, *oidcAuth, error) {
	var auth *oidcAuth
	if cfg.Auth.OIDC != nil {
		if cfg.Auth.Enabled {
			return nil, nil, errors.New("cannot combine OIDC and proxy authentication")
		}
		var err error
		auth, err = newOIDC(cfg.Auth.OIDC, transport)
		if err != nil {
			return nil, nil, err
		}
	}
	r := gin.New()
	r.Use(gin.LoggerWithConfig(gin.LoggerConfig{SkipQueryString: true}))
	if auth == nil {
		r.Use(gin.Recovery())
	} else {
		// Avoid debug recovery dumps with cookies and callback query strings.
		r.Use(gin.RecoveryWithWriter(nil))
		r.RedirectTrailingSlash = false
		r.Use(func(c *gin.Context) {
			c.Header("Cache-Control", "no-store")
			// Preserve Origin for same-origin form POSTs (logout).
			c.Header("Referrer-Policy", "same-origin")
			c.Header("X-Frame-Options", "DENY")
			c.Next()
		})
	}
	originProtection := http.NewCrossOriginProtection()
	r.Use(func(c *gin.Context) {
		if err := originProtection.Check(c.Request); err != nil {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "cross-origin request denied"})
			return
		}
		c.Next()
	})

	servers := NewServerHandler(db, hub)
	actions := NewActionHandler(db, hub)
	bios := NewBiosHandler(db, hub, cfg.Polling.BiosIntervalHours)
	vm := NewVirtualMediaHandler(db, hub)
	fw := NewFirmwareHandler(db, hub, cfg)
	storage := NewStorageHandler(db)
	eventlog := NewEventLogHandler(db)
	jobs := NewJobsHandler(db, hub)
	console := NewConsoleHandler(db)
	vnc := NewVNCHandler(db)
	settings := NewSettingsHandler(n)
	appliance := NewApplianceHandler(db, cfg.Server.Port)

	// The appliance health endpoint stays outside authentication so the
	// local OpenRC updater and container health checks can verify the new binary.
	r.GET("/healthz", Health)

	// Register only public endpoints above this boundary. In OIDC mode it
	// covers every subsequent route and the SPA fallback, including downloads.
	if auth != nil {
		r.GET("/login", auth.login)
		r.GET("/api/auth/oidc/login", auth.start)
		r.GET(callbackPath, auth.callback)
		// Sign out at Keycloak even if the local session is already gone.
		r.POST("/api/auth/logout", auth.logout)
		r.Use(auth.guard, auditRequest)
	}
	api := r.Group("/api/v1")
	if auth == nil {
		api.Use(AuthMiddleware(cfg.Auth), auditRequest)
	}
	{
		api.GET("/me", MeHandler(cfg.Auth))
		// Server CRUD
		api.GET("/servers", servers.List)
		api.POST("/servers", servers.Create)
		api.POST("/servers/test", servers.TestCredentials)
		api.GET("/servers/:id", servers.Get)
		api.PUT("/servers/:id", servers.Update)
		api.DELETE("/servers/:id", servers.Delete)
		api.POST("/servers/:id/test", servers.TestConnection)

		// Server data (cached)
		api.GET("/servers/:id/summary", servers.GetSummary)
		api.GET("/servers/:id/thermal", servers.GetCacheField("thermal_json"))
		api.GET("/servers/:id/power", servers.GetCacheField("power_json"))
		api.GET("/servers/:id/storage", storage.GetStorage)
		api.GET("/servers/:id/firmware", fw.GetInventory)
		api.GET("/servers/:id/eventlog", eventlog.GetLog)
		api.DELETE("/servers/:id/eventlog", eventlog.ClearLog)

		// Power actions
		api.POST("/servers/:id/power", actions.PowerAction)
		api.POST("/servers/bulk/power", actions.BulkPowerAction)

		// BIOS
		api.GET("/servers/:id/bios", bios.GetBios)
		api.GET("/servers/:id/bios/registry", bios.GetBiosRegistry)
		api.PATCH("/servers/:id/bios/settings", bios.SetBiosSettings)
		api.GET("/servers/:id/bios/pending", bios.GetPending)

		// Virtual Media
		api.GET("/servers/:id/virtualmedia", vm.GetStatus)
		api.POST("/servers/:id/virtualmedia/insert", vm.Insert)
		api.POST("/servers/:id/virtualmedia/eject", vm.Eject)

		// Firmware
		api.GET("/servers/:id/firmware/available", fw.GetAvailable)
		api.POST("/servers/:id/firmware/update", fw.QueueUpdate)
		api.POST("/servers/bulk/firmware/update", fw.BulkQueueUpdate)

		// Catalog (Dell DUP catalog metadata + manual refresh)
		api.GET("/catalog/info", fw.GetCatalogInfo)
		api.POST("/catalog/refresh", fw.RefreshCatalog)

		// Jobs
		api.GET("/servers/:id/jobs", jobs.GetServerJobs)      // local jobs we queued
		api.GET("/servers/:id/jobs/idrac", jobs.GetIDRACJobs) // live iDRAC job queue
		api.DELETE("/servers/:id/jobs/idrac/:jid", jobs.DeleteIDRACJob)
		api.POST("/servers/:id/jobs/:jid/dismiss", jobs.DismissFirmwareUpload)
		api.DELETE("/servers/:id/jobs/:jid", jobs.DeleteJob)
		api.DELETE("/servers/:id/jobs", jobs.ClearAllJobs)

		// Console: SSH/SOL (fallback)
		api.GET("/servers/:id/console", console.Connect)
		hostKey := api.Group("/servers/:id/console/host-key", func(c *gin.Context) {
			if !cfg.Auth.Authenticated() {
				c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "SSH host key management requires OIDC or proxy authentication. See the README for manual recovery."})
				return
			}
			c.Next()
		})
		hostKey.GET("", console.InspectHostKey)
		hostKey.DELETE("", console.ForgetHostKey)

		// Console: VNC/KVM via noVNC. /enable is idempotent — call it on every
		// open; it reads iDRAC state and only PATCHes when (re)configuration is needed.
		api.POST("/servers/:id/vnc/enable", vnc.Enable)
		api.GET("/servers/:id/vnc/proxy", vnc.Proxy)       // WebSocket TCP-tunnel
		api.GET("/servers/:id/vnc/password", vnc.Password) // RFB auth password
		api.POST("/servers/:id/vnc/reset", vnc.Reset)      // force re-configure on next /enable

		// Settings (SMTP / notifications)
		api.GET("/settings/notifications", settings.GetNotifications)
		api.PUT("/settings/notifications", settings.UpdateNotifications)
		api.POST("/settings/notifications/test", settings.TestNotifications)
		api.POST("/settings/notifications/digest-now", settings.SendDigestNow)

		// Appliance self-update. GET is read-only. POST updates only this LXC
		// service after an explicit UI confirmation; it never calls an iDRAC.
		api.GET("/appliance/update", appliance.GetUpdateStatus)
		api.POST("/appliance/update", appliance.ApplyUpdate)

		// Global views
		api.GET("/jobs", jobs.GetAllJobs)
		api.GET("/dashboard", getDashboard(db))
	}

	// WebSocket
	if auth == nil {
		r.GET("/ws", AuthMiddleware(cfg.Auth), auditRequest, hub.HandleWS)
	} else {
		r.GET("/ws", hub.HandleWS)
	}

	// Serve embedded SvelteKit SPA — static assets directly, unknown paths → index.html
	sub, _ := fs.Sub(staticFiles, "frontend/dist")
	r.NoRoute(spaHandler(sub))

	return r, auth, nil
}

func spaHandler(fsys fs.FS) gin.HandlerFunc {
	fileServer := http.FileServer(http.FS(fsys))
	return func(c *gin.Context) {
		path := c.Request.URL.Path
		if path == "/" || path == "" {
			path = "index.html"
		} else {
			// strip leading slash for fs.Stat
			path = path[1:]
		}
		if _, err := fs.Stat(fsys, path); err != nil {
			// unknown path → SPA fallback
			c.Request.URL.Path = "/"
		}
		fileServer.ServeHTTP(c.Writer, c.Request)
	}
}

func getDashboard(db *sqlx.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		// Join through servers so an orphaned cache row (left over from a
		// deleted server before fk enforcement was on) can't inflate the
		// online/offline counters past the total.
		var total, online, offline, activeJobs int
		err := db.QueryRow(`
			SELECT
				COUNT(*),
				COALESCE(SUM(CASE WHEN c.status = 'online' THEN 1 ELSE 0 END), 0),
				COALESCE(SUM(CASE WHEN c.status = 'offline' THEN 1 ELSE 0 END), 0),
				(SELECT COUNT(*) FROM jobs WHERE status IN ('queued','running'))
			FROM servers s
			LEFT JOIN server_cache c ON c.server_id = s.id`).Scan(&total, &online, &offline, &activeJobs)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "dashboard query failed"})
			return
		}

		errCount := total - online - offline
		if errCount < 0 {
			errCount = 0
		}
		c.JSON(http.StatusOK, gin.H{
			"total_servers": total,
			"online":        online,
			"offline":       offline,
			"error":         errCount,
			"active_jobs":   activeJobs,
		})
	}
}
