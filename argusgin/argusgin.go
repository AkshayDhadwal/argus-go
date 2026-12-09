// Package argusgin records gin's requests in Argus, by route (c.FullPath()), with the error of a request that ended
// with a 5xx (c.Error, or a panic). Add it after gin.Default()'s middleware:
//
//	defer argus.Start()()
//	r := gin.Default()
//	r.Use(argusgin.Middleware())
package argusgin

import (
	"net/http"

	"apm.onebyphantom.com/go/argus"
	"github.com/gin-gonic/gin"
)

// Middleware records each request. Without argus.Start it does nothing.
func Middleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		req, _, r := argus.BeginRequest(c.Writer, c.Request)
		if req == nil {
			c.Next()
			return
		}
		c.Request = r
		defer func() {
			if v := recover(); v != nil {
				if v != http.ErrAbortHandler {
					req.Panic(v) // gin.Recovery, outside this middleware, answers 500
				}
				req.SetStatus(http.StatusInternalServerError)
				req.End(c.FullPath(), nil)
				panic(v)
			}
		}()
		c.Next()
		req.SetStatus(c.Writer.Status())
		var err error
		if last := c.Errors.Last(); last != nil {
			err = last.Err
		}
		req.End(c.FullPath(), err)
	}
}
