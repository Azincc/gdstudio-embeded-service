package middleware

import (
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

// RateLimit caps /v1 requests per TCP peer in each minute, including failed authentication.
func RateLimit(requestsPerMinute int) gin.HandlerFunc {
	var mu sync.Mutex
	var reset time.Time
	counts := make(map[string]int)
	return func(c *gin.Context) {
		ip := c.RemoteIP()
		mu.Lock()
		now := time.Now()
		if !now.Before(reset) {
			clear(counts)
			reset = now.Add(time.Minute)
		}
		if counts[ip] >= requestsPerMinute {
			retry := (reset.Sub(now) + time.Second - 1) / time.Second
			mu.Unlock()
			c.Header("Retry-After", strconv.FormatInt(int64(retry), 10))
			c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{"error": "rate limit exceeded"})
			return
		}
		counts[ip]++
		mu.Unlock()
		c.Next()
	}
}
