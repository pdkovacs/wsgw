package logging

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rs/xid"
	"github.com/rs/zerolog"
)

// RequestLogger logs each request, and puts a logger with the request's details in its context.
func RequestLogger(unitName string) func(g *gin.Context) {
	return func(g *gin.Context) {
		start := time.Now()

		r := g.Request
		l := Get().With().
			Str("req_xid", xid.New().String()).
			Str("req_method", g.Request.Method).
			Str("req_url", g.Request.URL.RequestURI()).
			Str("req_remote_addr", r.RemoteAddr).
			Logger()
		l.Debug().Str("unit", unitName).
			Str("user_agent", g.Request.UserAgent()).
			Msg("incoming request starting")
		g.Request = r.WithContext(l.WithContext(r.Context()))

		defer func() {
			statusCode := g.Writer.Status()

			panicVal := recover()
			if panicVal != nil {
				statusCode = http.StatusInternalServerError // ensure that the status code is updated
				panic(panicVal)                             // continue panicking
			}

			// A line for every push would be too much for production, unless something is wrong with it
			level := zerolog.DebugLevel
			if statusCode >= http.StatusBadRequest {
				level = zerolog.InfoLevel
			}
			l.WithLevel(level).
				Int("status_code", statusCode).
				Dur("elapsed_ms", time.Since(start)).
				Msg("incoming request finished")
		}()

		g.Next()
	}
}
