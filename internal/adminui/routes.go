package adminui

import (
	_ "embed"
	"net/http"

	"github.com/gin-gonic/gin"
)

//go:embed assets/index.html
var index []byte

//go:embed assets/admin.css
var stylesheet []byte

//go:embed assets/admin.js
var script []byte

// Register serves the login shell. All service data is loaded from authenticated API routes.
func Register(r *gin.Engine) {
	serve := func(path, contentType string, data []byte) {
		r.Match([]string{http.MethodGet, http.MethodHead}, path, func(c *gin.Context) {
			c.Header("Cache-Control", "no-cache")
			c.Header("X-Content-Type-Options", "nosniff")
			c.Header("Referrer-Policy", "no-referrer")
			c.Header("Content-Security-Policy", "default-src 'none'; style-src 'self'; script-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
			c.Data(http.StatusOK, contentType, data)
		})
	}
	serve("/", "text/html; charset=utf-8", index)
	serve("/assets/admin.css", "text/css; charset=utf-8", stylesheet)
	serve("/assets/admin.js", "text/javascript; charset=utf-8", script)
}
