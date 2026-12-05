package middleware

import (
	"net/http"

	"github.com/azin/gdstudio-embed-service/internal/config"
	"github.com/gin-gonic/gin"
)

// Auth API Key 认证中间件
func Auth(cfg *config.SecurityConfig) gin.HandlerFunc {
	// 构建 API Key 映射
	validKeys := make(map[string]string)
	for _, key := range cfg.APIKeys {
		validKeys[key.Key] = key.Name
	}

	return func(c *gin.Context) {
		apiKey := c.GetHeader("X-API-Key")
		switch apiKey {
		case "":
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "missing X-API-Key header"})
			return
		case "dev-api-key-please-change-in-production", "your-secure-api-key-here", "your-secure-api-key", "change-me":
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "请在部署配置中设置私有 API_KEY 并重启服务。"})
			return
		}

		// 验证 API Key
		if name, ok := validKeys[apiKey]; ok {
			c.Set("api_key_name", name)
			c.Next()
			return
		}

		c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid api key"})
		c.Abort()
	}
}

// CORS 跨域中间件
func CORS() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Writer.Header().Set("Access-Control-Allow-Origin", "*")
		c.Writer.Header().Set("Access-Control-Allow-Headers", "Content-Type, Content-Length, Accept-Encoding, X-CSRF-Token, Authorization, accept, origin, Cache-Control, X-Requested-With, X-API-Key")
		c.Writer.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS, GET, PATCH, PUT, DELETE")

		if c.Request.Method == "OPTIONS" {
			c.AbortWithStatus(http.StatusNoContent)
			return
		}

		c.Next()
	}
}
