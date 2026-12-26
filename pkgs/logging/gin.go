package logging

import (
	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"
)

// NewGinEngine is gin.Default, but writes gin's access log only at debug level: it has a line for every request, which means
// one for every push.
func NewGinEngine() *gin.Engine {
	engine := gin.New()
	log := Get()
	if log.GetLevel() <= zerolog.DebugLevel {
		engine.Use(gin.Logger())
	}
	engine.Use(gin.Recovery())
	return engine
}
