package logging

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
)

// At info level, only failed requests are logged.
func TestRequestLoggerAtInfoLevel(t *testing.T) {
	Get() // so that it doesn't replace the logger below
	original, originalWriter := log, gin.DefaultWriter
	defer func() { log, gin.DefaultWriter = original, originalWriter }()
	var out bytes.Buffer
	log = zerolog.New(&out).Level(zerolog.InfoLevel)
	gin.DefaultWriter = &out

	engine := NewGinEngine()
	engine.Use(RequestLogger("test"))
	engine.GET("/:status", func(g *gin.Context) {
		if g.Param("status") == "bad" {
			g.Status(http.StatusTooManyRequests)
		}
	})
	out.Reset() // gin has listed the routes

	engine.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/good", nil))
	assert.Empty(t, out.String())

	engine.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/bad", nil))
	assert.Contains(t, out.String(), `"status_code":429`)
	assert.Equal(t, 1, bytes.Count(out.Bytes(), []byte("\n")))
}
