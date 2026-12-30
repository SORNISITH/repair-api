// Demo of repair-api: go run ./example, then open http://127.0.0.1:8118
package main

import (
	"context"
	"database/sql"
	_ "embed"
	"html/template"
	"log"
	"net/http"
	"time"

	repairapi "github.com/SORNISITH/repair-api"
	themeui "github.com/SORNISITH/theme-ui"
	"github.com/gin-gonic/gin"
	_ "modernc.org/sqlite"
)

//go:embed index.html
var pageText string

var page = template.Must(template.New("page").Parse(pageText))

// check [Private]: stops the demo on a setup error.
func check(err error) {
	if err != nil {
		log.Fatal(err)
	}
}

func main() {
	db, err := sql.Open("sqlite", ":memory:")
	check(err)
	db.SetMaxOpenConns(1)
	r := gin.New()
	check(themeui.New(themeui.Config{Router: r, Pick: func(c *gin.Context) themeui.Theme {
		name, _ := c.Cookie("theme")
		theme, _ := themeui.Find(name)
		return theme
	}}).Init())
	repairs := repairapi.New(repairapi.Config{Router: r, DB: db, Dialect: "sqlite", Admin: func(*gin.Context) {}, TimeZone: time.UTC})
	check(repairs.Init())
	ctx := context.Background()
	today := time.Now().UTC()
	unit, err := repairs.SaveUnit(ctx, repairapi.Unit{
		Serial: "SN-1001", Product: "Coffee Grinder",
		SoldAt: today.AddDate(0, -3, 0).Format(time.DateOnly), Until: today.AddDate(1, 0, 0).Format(time.DateOnly),
	})
	check(err)
	ticket, err := repairs.Open(ctx, repairapi.Ticket{Serial: unit.Serial, Name: "Dara", Phone: "012 345 678", Problem: "Motor makes noise"})
	check(err)
	ticket, err = repairs.Change(ctx, ticket.Code, func(t *repairapi.Ticket) error {
		t.Price = 2500
		t.Status = "waiting_answer"
		t.Message = "The motor must be changed."
		return nil
	})
	check(err)
	r.GET("/", func(c *gin.Context) {
		if name, set := c.GetQuery("theme"); set {
			if theme, ok := themeui.Find(name); ok {
				c.SetCookie("theme", theme.Name, 0, "/", "", false, true)
			} else {
				c.SetCookie("theme", "", -1, "/", "", false, true)
			}
			c.Redirect(http.StatusSeeOther, "/")
			return
		}
		name, _ := c.Cookie("theme")
		theme, _ := themeui.Find(name)
		c.Header("Content-Type", "text/html; charset=utf-8")
		err := page.Execute(c.Writer, gin.H{"Themes": themeui.Themes, "Theme": theme, "Serial": unit.Serial, "Code": ticket.Code, "Phone": ticket.Phone})
		if err != nil {
			log.Print(err)
		}
	})
	check(r.Run("127.0.0.1:8118"))
}
