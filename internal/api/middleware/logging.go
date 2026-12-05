package middleware

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

func RequestLogger(log *zap.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		c.Next()
		status := c.Writer.Status()
		path := c.Request.URL.EscapedPath()
		if (path == "/healthz" || path == "/readyz") && status == http.StatusOK {
			return
		}
		level := zap.InfoLevel
		if status >= http.StatusInternalServerError {
			level = zap.ErrorLevel
		} else if status >= http.StatusBadRequest {
			level = zap.WarnLevel
		}
		log.Log(level, "HTTP request", zap.String("method", c.Request.Method),
			zap.String("path", path), zap.Int("status", status), zap.Duration("duration", time.Since(start)))
	}
}

func Recovery(log *zap.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		defer func() {
			if recovered := recover(); recovered != nil {
				log.Error("panic handling HTTP request", zap.Any("panic", recovered),
					zap.String("method", c.Request.Method), zap.String("path", c.Request.URL.EscapedPath()), zap.Stack("stack"))
				c.AbortWithStatus(http.StatusInternalServerError)
			}
		}()
		c.Next()
	}
}
