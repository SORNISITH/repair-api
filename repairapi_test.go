package repairapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	dbconnector "github.com/SORNISITH/db-connector"
	"github.com/gin-gonic/gin"
)

func call(t *testing.T, r http.Handler, user, method, path, body string, status int, into any) string {
	t.Helper()
	q := httptest.NewRequest(method, path, strings.NewReader(body))
	q.Header.Set("X-User", user)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, q)
	if w.Code != status {
		t.Fatalf("%s %s %s: %d, want %d: %s", user, method, path, w.Code, status, w.Body)
	}
	if into != nil {
		if err := json.Unmarshal(w.Body.Bytes(), into); err != nil {
			t.Fatal(err, w.Body)
		}
	}
	return w.Body.String()
}

func onlyBoss(c *gin.Context) {
	if c.GetHeader("X-User") != "boss" {
		c.AbortWithStatus(http.StatusForbidden)
	}
}

func TestRepairStory(t *testing.T) {
	gin.SetMode(gin.TestMode)
	eachDatabase(t, func(t *testing.T, db *sql.DB, dialect, prefix string) {
		r, told := gin.New(), []string{}
		var telling sync.Mutex
		m := New(Config{Router: r, DB: db, Dialect: dialect, TablePrefix: prefix, Admin: onlyBoss, Limit: func(*gin.Context) {}, OnChange: func(_ context.Context, t Ticket) {
			telling.Lock()
			defer telling.Unlock()
			told = append(told, t.Status)
		}})
		if err := m.Init(); err != nil {
			t.Fatal(err)
		}
		const path = "/api/repairs"
		today := time.Now()
		call(t, r, "ann", "POST", path+"/admin/units", `{"serial":"a","product":"b"}`, 403, nil)
		call(t, r, "boss", "POST", path+"/admin/units", `{"serial":"a","product":"b","warranty_until":"31/12/2026"}`, 400, nil)
		call(t, r, "boss", "POST", path+"/admin/units", `{"serial":"sn 1-a","product":"Laptop","order_id":"o1","note":"secret","warranty_until":"`+today.Format(time.DateOnly)+`"}`, 200, nil)
		call(t, r, "boss", "POST", path+"/admin/units", `{"serial":"SN2","product":"Old","warranty_until":"`+today.AddDate(0, 0, -1).Format(time.DateOnly)+`"}`, 200, nil)
		if text := call(t, r, "", "GET", path+"/warranty/SN1-A", "", 200, nil); !strings.Contains(text, `"warranty":true`) || strings.Contains(text, "secret") || strings.Contains(text, "o1") {
			t.Error(text)
		}
		if text := call(t, r, "", "GET", path+"/warranty/sn2", "", 200, nil); !strings.Contains(text, `"warranty":false`) {
			t.Error(text)
		}
		call(t, r, "", "GET", path+"/warranty/none", "", 404, nil)
		var units []Unit
		if call(t, r, "boss", "GET", path+"/admin/units?q=sn1", "", 200, &units); len(units) != 1 {
			t.Error(units)
		}

		var ticket Ticket
		call(t, r, "boss", "POST", path+"/admin/tickets", `{"serial":"sn1-a","name":"Ann","problem":"no picture"}`, 400, nil)
		call(t, r, "boss", "POST", path+"/admin/tickets", `{"serial":"sn1-a","name":"Ann","phone":"012 345 678","problem":"no picture","note":"old customer"}`, 200, &ticket)
		if ticket.Product != "Laptop" || !ticket.Warranty || ticket.Status != "received" || len(ticket.Code) != 9 {
			t.Fatalf("%+v", ticket)
		}
		track := func(phone string, status int) string {
			t.Helper()
			return call(t, r, "", "POST", path+"/track", `{"code":" `+strings.ToLower(ticket.Code)+`","phone":"`+phone+`"}`, status, nil)
		}
		track("099 999 999", 404)
		track("", 404)
		if text := track("+855 12-345-678", 200); strings.Contains(text, "old customer") || !strings.Contains(text, "waiting_parts") {
			t.Error(text)
		}
		change := func(body string, status int) {
			t.Helper()
			call(t, r, "boss", "PUT", path+"/admin/tickets/"+ticket.Code, body, status, nil)
		}
		answer := func(price int, yes bool, status int) string {
			t.Helper()
			return call(t, r, "", "POST", path+"/answer", fmt.Sprintf(`{"code":"%s","phone":"012345678","price":%d,"yes":%v}`, ticket.Code, price, yes), status, nil)
		}
		change(`{"status":"flying"}`, 400)
		change(`{"price":-1}`, 400)
		change(`{"status":"waiting_answer","price":2500,"message":"new screen"}`, 200)
		answer(2000, true, 409)
		if text := answer(2500, false, 200); !strings.Contains(text, `"refused":true`) || strings.Contains(text, "old customer") {
			t.Error(text)
		}
		answer(2500, true, 200)
		answer(2500, false, 409)
		if now, err := m.Ticket(t.Context(), ticket.Code); err != nil || now.Agreed != 2500 || now.Refused || now.Note != "old customer" || now.Message != "new screen" {
			t.Errorf("%+v %v", now, err)
		}
		change(`{"price":3000}`, 200)
		if now, _ := m.Ticket(t.Context(), ticket.Code); now.Agreed != 0 {
			t.Error("the old yes counts for a new price")
		}
		change(`{"note":"only a note"}`, 200)
		if got := strings.Join(told, " "); got != "received waiting_answer waiting_answer waiting_answer waiting_answer" {
			t.Error(got)
		}

		var wg sync.WaitGroup
		var mu sync.Mutex
		saved := 0
		for range 6 {
			wg.Go(func() {
				if _, err := m.Change(context.Background(), ticket.Code, func(t *Ticket) error { t.Price++; return nil }); err == nil {
					mu.Lock()
					saved++
					mu.Unlock()
				}
			})
		}
		wg.Wait()
		if now, _ := m.Ticket(t.Context(), ticket.Code); now.Price != 3000+int64(saved) || saved == 0 {
			t.Error("a change is lost: ", now.Price, saved)
		}
		change(`{"status":"returned"}`, 200)
		if open, err := m.Tickets(t.Context(), "", 1); err != nil || len(open) != 0 {
			t.Error(open, err)
		}
	})
}

func eachDatabase(t *testing.T, test func(t *testing.T, db *sql.DB, dialect, prefix string)) {
	for name, dsn := range map[string]string{
		"sqlite":   filepath.Join(t.TempDir(), "test.db"),
		"postgres": env("DB_TEST_POSTGRES_DSN", "postgres://nzshare:nzshare@127.0.0.1:5432/nzshare?sslmode=disable"),
		"mysql":    env("DB_TEST_MYSQL_DSN", "nzshare:nzshare@tcp(127.0.0.1:3306)/nzshare?parseTime=true"),
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			db, err := dbconnector.Open(ctx, dbconnector.Config{Dialect: dbconnector.Dialect(name), DSN: dsn})
			if err != nil {
				if name == "sqlite" {
					t.Fatal(err)
				}
				t.Skip("no server: ", err)
			}
			prefix := fmt.Sprintf("nz_t%d_", time.Now().UnixNano()%1e10)
			t.Cleanup(func() {
				for _, table := range []string{"units", "tickets"} {
					if _, err := db.DB.Exec("DROP TABLE IF EXISTS " + prefix + table); err != nil {
						t.Error(err)
					}
				}
				db.Close()
			})
			test(t, db.DB, name, prefix)
		})
	}
}

func env(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

func TestLinksAndPaid(t *testing.T) {
	eachDatabase(t, func(t *testing.T, db *sql.DB, dialect, prefix string) {
		m := New(Config{DB: db, Dialect: dialect, TablePrefix: prefix, Links: func(_ context.Context, k Ticket) []Link { return []Link{{"Pay " + k.Code, "/pay"}} }})
		r := gin.New()
		m.config.Router, m.config.Admin = r, func(*gin.Context) {}
		if err := m.Init(); err != nil {
			t.Fatal(err)
		}
		k, err := m.Open(t.Context(), Ticket{Product: "Phone", Name: "Ann", Phone: "012345678", Problem: "dead", Price: 500, Paid: 99})
		if err != nil || k.Paid != 0 {
			t.Fatal(k, err)
		}
		if k, err = m.Change(t.Context(), k.Code, func(k *Ticket) error { k.Paid = 500; return nil }); err != nil || k.Paid != 500 {
			t.Error(k, err)
		}
		if k, err = m.Ticket(t.Context(), k.Code); err != nil || k.Paid != 500 {
			t.Error("not saved: ", k, err)
		}
		q := httptest.NewRequest("POST", "/api/repairs/track", strings.NewReader(`{"code":"`+k.Code+`","phone":"012345678"}`))
		w := httptest.NewRecorder()
		if r.ServeHTTP(w, q); !strings.Contains(w.Body.String(), `"links":[{"text":"Pay `+k.Code) {
			t.Error(w.Body)
		}
	})
}
