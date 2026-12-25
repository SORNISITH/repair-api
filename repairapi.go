// Package repairapi:
//
//	repairs := repairapi.New(repairapi.Config{Router: r, DB: db.DB, Dialect: string(db.Dialect), Admin: perms.Require("repairs", "manage")})
//	err := repairs.Init()
//
// Routes: GET /api/repairs/warranty/:serial  POST /api/repairs/track  POST /api/repairs/answer  /api/repairs/admin
// Custom: Config{Steps: []string{"received", "repairing", "ready", "returned"}, OnChange: sendSMS}
package repairapi

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	dbtable "github.com/SORNISITH/db-table"
	guardapi "github.com/SORNISITH/guard-api"
	"github.com/gin-gonic/gin"
)

// Unit [Public]: one sold thing with its serial number.
type Unit struct {
	Serial    string `json:"serial" db:"serial,key,size=100"`
	Product   string `json:"product" db:"product,size=200"`
	OrderID   string `json:"order_id" db:"order_id,size=100,index"`
	SoldAt    string `json:"sold_at" db:"sold_at,size=10"`               // "2026-12-31"
	Until     string `json:"warranty_until" db:"warranty_until,size=10"` // last day with warranty, "" = none
	Note      string `json:"note" db:"note,size=500"`                    // only for the shop
	CreatedAt int64  `json:"created_at" db:"created_at,index"`
}

// Ticket [Public]: one repair.
type Ticket struct {
	Code      string `json:"code" db:"code,key,size=20"` // for the customer, "K7QF-29XM"
	Serial    string `json:"serial" db:"serial,size=100,index"`
	Product   string `json:"product" db:"product,size=200"`
	Name      string `json:"name" db:"name,size=100"`
	Phone     string `json:"phone" db:"phone,size=30,index"`
	Problem   string `json:"problem" db:"problem"`
	Status    string `json:"status" db:"status,size=40,index"` // one of Config.Steps
	Warranty  bool   `json:"warranty" db:"warranty"`           // true on the day it came in
	Price     int64  `json:"price" db:"price"`                 // cents, 0 = free
	Agreed    int64  `json:"agreed" db:"agreed"`               // price the customer said yes to
	Refused   bool   `json:"refused" db:"refused"`             // the customer said no to the price
	Paid      int64  `json:"paid" db:"paid"`                   // cents the shop has received
	Message   string `json:"message" db:"message,size=1000"`   // for the customer
	Note      string `json:"note,omitempty" db:"note"`         // only for the shop
	CreatedAt int64  `json:"created_at" db:"created_at,index"`
	UpdatedAt int64  `json:"updated_at" db:"updated_at"`
}

// Link [Public]: a button for the customer, "Pay $12.50" or "News on Telegram".
type Link struct {
	Text string `json:"text"`
	URL  string `json:"url"`
}

// Frontend [Interface]: mounts the pages.
type Frontend interface {
	Mount(router gin.IRouter, api string, steps []string) error
}

// Config [Public]: settings and dependencies.
type Config struct {
	Router      gin.IRouter                                     // r, or nil -> no routes
	DB          *sql.DB                                         // required
	Dialect     string                                          // "sqlite" (default) | "postgres" | "mysql"
	TablePrefix string                                          // "nz_repair_" (default)
	Prefix      string                                          // "/api/repairs" (default)
	Steps       []string                                        // repairapi.DefaultSteps() (default), the first one is for new tickets
	TimeZone    *time.Location                                  // time.Local (default), for the last day of the warranty
	OnChange    func(ctx context.Context, ticket Ticket)        // tell the customer: SMS, Telegram; runs after a new ticket, step, price or answer
	Links       func(ctx context.Context, ticket Ticket) []Link // buttons on the page of the customer: pay, Telegram
	UI          Frontend                                        // repairui.New(repairui.Config{}), or nil -> no pages
	Limit       gin.HandlerFunc                                 // guardapi.Limit(6, 10) (default), for each visitor
	Admin       gin.HandlerFunc                                 // perms.Require("repairs", "manage"); nil -> no admin routes
	Logger      *slog.Logger                                    // slog.Default() (default)
}

// Module [Public]: saves serial numbers and repairs.
type Module struct {
	config  Config
	units   dbtable.Table[Unit]
	tickets dbtable.Table[Ticket]
}

// Error [Public]: a message for the user with its HTTP status.
type Error struct {
	Status  int
	Message string
}

// Error [Public]: returns the message.
func (e *Error) Error() string { return e.Message }

var (
	ErrNotFound error = &Error{http.StatusNotFound, "not found, check the number"}
	ErrChanged  error = &Error{http.StatusConflict, "the price has changed, look again"}
)

// DefaultSteps [Public]: steps of a repair.
func DefaultSteps() []string {
	return []string{"received", "checking", "waiting_answer", "waiting_parts", "repairing", "ready", "returned"}
}

// New [Public]: creates the module.
func New(config Config) *Module {
	if config.Dialect == "" {
		config.Dialect = "sqlite"
	}
	if config.TablePrefix == "" {
		config.TablePrefix = "nz_repair_"
	}
	if config.Prefix == "" {
		config.Prefix = "/api/repairs"
	}
	if len(config.Steps) == 0 {
		config.Steps = DefaultSteps()
	}
	if config.TimeZone == nil {
		config.TimeZone = time.Local
	}
	if config.Limit == nil {
		config.Limit = guardapi.Limit(6, 10)
	}
	if config.Logger == nil {
		config.Logger = slog.Default()
	}
	return &Module{
		config:  config,
		units:   dbtable.Table[Unit]{DB: config.DB, Dialect: config.Dialect, Name: config.TablePrefix + "units"},
		tickets: dbtable.Table[Ticket]{DB: config.DB, Dialect: config.Dialect, Name: config.TablePrefix + "tickets"},
	}
}

// Init [Public]: creates the tables and mounts the routes.
func (m *Module) Init() error {
	c := m.config
	if c.DB == nil {
		return errors.New("repair-api: DB is required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := errors.Join(m.units.Sync(ctx), m.tickets.Sync(ctx)); err != nil {
		return fmt.Errorf("repair-api: %w", err)
	}
	if c.Router == nil {
		return nil
	}
	r := c.Router.Group(c.Prefix)
	r.GET("/warranty/:serial", c.Limit, m.handleWarranty)
	r.POST("/track", c.Limit, m.handleTrack)
	r.POST("/answer", c.Limit, m.handleAnswer)
	if c.Admin != nil {
		admin := r.Group("/admin", c.Admin)
		admin.GET("/units", m.handleUnits)
		admin.POST("/units", m.handleSaveUnit)
		admin.GET("/tickets", m.handleTickets)
		admin.POST("/tickets", m.handleOpen)
		admin.GET("/tickets/:code", m.handleTicket)
		admin.PUT("/tickets/:code", m.handleChange)
	}
	if c.UI != nil {
		return c.UI.Mount(c.Router, c.Prefix, c.Steps)
	}
	return nil
}

// serial [Private]: "sn 12-ab " -> "SN12-AB", so typing it differently finds the same thing.
func serial(text string) string { return strings.ToUpper(strings.Join(strings.Fields(text), "")) }

// day [Private]: checks a day like "2026-12-31", "" is allowed.
func day(name, text string) error {
	if _, err := time.Parse(time.DateOnly, text); text != "" && err != nil {
		return &Error{http.StatusBadRequest, name + ": use a day like 2026-12-31"}
	}
	return nil
}

// covered [Private]: tells if today has warranty.
func (m *Module) covered(u Unit) bool {
	return u.Until != "" && time.Now().In(m.config.TimeZone).Format(time.DateOnly) <= u.Until
}

// SaveUnit [Public]: saves a sold serial number, or changes it.
func (m *Module) SaveUnit(ctx context.Context, u Unit) (Unit, error) {
	u.Serial = serial(u.Serial)
	if err := errors.Join(clean("serial", &u.Serial, 100, true), clean("product", &u.Product, 200, true), clean("order_id", &u.OrderID, 100, false), clean("note", &u.Note, 500, false),
		day("sold_at", u.SoldAt), day("warranty_until", u.Until)); err != nil {
		return u, err
	}
	old, err := m.Unit(ctx, u.Serial)
	if errors.Is(err, ErrNotFound) {
		u.CreatedAt = time.Now().UnixMilli()
		return u, m.units.Insert(ctx, u)
	}
	if err != nil {
		return u, err
	}
	u.CreatedAt = old.CreatedAt
	_, err = m.units.Exec(ctx, "UPDATE {t} SET product = ?, order_id = ?, sold_at = ?, warranty_until = ?, note = ? WHERE serial = ?", u.Product, u.OrderID, u.SoldAt, u.Until, u.Note, u.Serial)
	return u, err
}

// Unit [Public]: finds a sold thing by its serial number.
func (m *Module) Unit(ctx context.Context, number string) (Unit, error) {
	return one(m.units.Find(ctx, "WHERE serial = ?", serial(number)))
}

// Units [Public]: returns sold things, newest first; search finds the start of a serial number or an order.
func (m *Module) Units(ctx context.Context, search string, page int) ([]Unit, error) {
	offset := (min(max(page, 1), 1_000_000) - 1) * 50
	if search == "" {
		return m.units.Find(ctx, "ORDER BY created_at DESC, serial LIMIT 50 OFFSET ?", offset)
	}
	like := strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(serial(search)) + "%"
	return m.units.Find(ctx, "WHERE serial LIKE ? ESCAPE '!' OR order_id = ? ORDER BY created_at DESC, serial LIMIT 50 OFFSET ?", like, strings.TrimSpace(search), offset)
}

// one [Private]: returns the first row, or ErrNotFound.
func one[T any](rows []T, err error) (T, error) {
	var row T
	if err == nil && len(rows) == 0 {
		err = ErrNotFound
	}
	if err == nil {
		row = rows[0]
	}
	return row, err
}

// newCode [Private]: returns a code that is easy to read, "K7QF-29XM".
func newCode() string {
	const letters = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789" // 32, without I O 0 1
	random := make([]byte, 8)
	_, _ = rand.Read(random)
	for i := range random {
		random[i] = letters[random[i]%32]
	}
	return string(random[:4]) + "-" + string(random[4:])
}

// digits [Private]: keeps the numbers of a phone without the country, "+855 12 345" and "012 345" are the same.
func digits(phone string) string {
	only := strings.Map(func(r rune) rune {
		if r < '0' || r > '9' {
			return -1
		}
		return r
	}, phone)
	if strings.HasPrefix(strings.TrimSpace(phone), "+855") || strings.HasPrefix(only, "00855") {
		only = strings.TrimPrefix(strings.TrimPrefix(only, "00"), "855")
	}
	return strings.TrimLeft(only, "0")
}

// Open [Public]: saves a new repair; a known serial number fills in product and warranty.
func (m *Module) Open(ctx context.Context, t Ticket) (Ticket, error) {
	t.Serial = serial(t.Serial)
	if err := m.check(&t); err != nil {
		return t, err
	}
	t.Warranty = false
	if t.Serial != "" {
		u, err := m.Unit(ctx, t.Serial)
		if err == nil {
			t.Product, t.Warranty = u.Product, m.covered(u)
		} else if !errors.Is(err, ErrNotFound) {
			return t, err
		}
	}
	if t.Product == "" {
		return t, &Error{http.StatusBadRequest, "product is required"}
	}
	t.Code, t.Status, t.Agreed, t.Paid, t.Refused = newCode(), m.config.Steps[0], 0, 0, false
	t.CreatedAt = time.Now().UnixMilli()
	t.UpdatedAt = t.CreatedAt
	if err := m.tickets.Insert(ctx, t); err != nil {
		return t, err
	}
	m.changed(ctx, t)
	return t, nil
}

// check [Private]: cleans and checks the texts and the price.
func (m *Module) check(t *Ticket) error {
	if err := errors.Join(clean("serial", &t.Serial, 100, false), clean("product", &t.Product, 200, false), clean("name", &t.Name, 100, true), clean("phone", &t.Phone, 30, true),
		clean("problem", &t.Problem, 2000, true), clean("message", &t.Message, 1000, false), clean("note", &t.Note, 5000, false)); err != nil {
		return err
	}
	if len(digits(t.Phone)) < 5 {
		return &Error{http.StatusBadRequest, "wrong phone"}
	}
	if t.Price < 0 || t.Paid < 0 {
		return &Error{http.StatusBadRequest, "price and paid cannot be below 0"}
	}
	return nil
}

// Ticket [Public]: returns a repair.
func (m *Module) Ticket(ctx context.Context, code string) (Ticket, error) {
	return one(m.tickets.Find(ctx, "WHERE code = ?", strings.ToUpper(strings.TrimSpace(code))))
}

// Tickets [Public]: returns repairs, oldest change first; status "" = all that are not at the last step.
func (m *Module) Tickets(ctx context.Context, status string, page int) ([]Ticket, error) {
	where, value := "status = ?", status
	if status == "" {
		where, value = "status <> ?", m.config.Steps[len(m.config.Steps)-1]
	}
	return m.tickets.Find(ctx, "WHERE "+where+" ORDER BY updated_at, code LIMIT 50 OFFSET ?", value, (min(max(page, 1), 1_000_000)-1)*50)
}

// Change [Public]: changes step, price, message or note; a new price needs a new answer of the customer.
func (m *Module) Change(ctx context.Context, code string, change func(t *Ticket) error) (Ticket, error) {
	old, err := m.Ticket(ctx, code)
	if err != nil {
		return old, err
	}
	t := old
	if err := change(&t); err != nil {
		return old, err
	}
	if err := m.check(&t); err != nil {
		return old, err
	}
	if !slices.Contains(m.config.Steps, t.Status) {
		return old, &Error{http.StatusBadRequest, "unknown status, use: " + strings.Join(m.config.Steps, ", ")}
	}
	if t.Price != old.Price {
		t.Agreed, t.Refused = 0, false
	}
	t.UpdatedAt = max(time.Now().UnixMilli(), old.UpdatedAt+1)
	// updated_at guards the row: two people who change it together do not lose a change.
	n, err := m.tickets.Exec(ctx, "UPDATE {t} SET name = ?, phone = ?, problem = ?, status = ?, price = ?, paid = ?, agreed = ?, refused = ?, message = ?, note = ?, updated_at = ? WHERE code = ? AND updated_at = ?",
		t.Name, t.Phone, t.Problem, t.Status, t.Price, t.Paid, t.Agreed, t.Refused, t.Message, t.Note, t.UpdatedAt, old.Code, old.UpdatedAt)
	if err != nil {
		return old, err
	}
	if n == 0 {
		return old, &Error{http.StatusConflict, "someone else changed it, load it again"}
	}
	t.Code, t.Serial, t.Product, t.Warranty, t.CreatedAt = old.Code, old.Serial, old.Product, old.Warranty, old.CreatedAt
	if t.Status != old.Status || t.Price != old.Price || t.Paid != old.Paid || t.Message != old.Message || t.Refused != old.Refused || t.Agreed != old.Agreed {
		m.changed(ctx, t)
	}
	return t, nil
}

// Track [Public]: returns a repair for the customer who knows the code and the phone number.
func (m *Module) Track(ctx context.Context, code, phone string) (Ticket, error) {
	t, err := m.Ticket(ctx, code)
	if err == nil && digits(t.Phone) != digits(phone) {
		err = ErrNotFound
	}
	if err != nil {
		return Ticket{}, err
	}
	t.Note = ""
	return t, nil
}

// Answer [Public]: saves yes or no of the customer to the price they saw.
func (m *Module) Answer(ctx context.Context, code, phone string, price int64, yes bool) (Ticket, error) {
	if _, err := m.Track(ctx, code, phone); err != nil {
		return Ticket{}, err
	}
	t, err := m.Change(ctx, code, func(t *Ticket) error {
		if t.Price != price || price == 0 {
			return ErrChanged
		}
		if t.Agreed == price || t.Status == "ready" || t.Status == m.config.Steps[len(m.config.Steps)-1] {
			return &Error{http.StatusConflict, "you cannot change the answer any more, call the shop"}
		}
		t.Refused, t.Agreed = !yes, 0
		if yes {
			t.Agreed = price
		}
		return nil
	})
	t.Note = ""
	return t, err
}

// changed [Private]: tells the app about a change.
func (m *Module) changed(ctx context.Context, t Ticket) {
	if m.config.OnChange != nil {
		m.config.OnChange(context.WithoutCancel(ctx), t)
	}
}

// clean [Private]: removes spaces around the text and letters that databases refuse, and checks its length.
func clean(name string, text *string, size int, required bool) error {
	*text = strings.TrimSpace(strings.ReplaceAll(strings.ToValidUTF8(*text, ""), "\x00", ""))
	if required && *text == "" {
		return &Error{http.StatusBadRequest, name + " is required"}
	}
	if len([]rune(*text)) > size {
		return &Error{http.StatusBadRequest, fmt.Sprintf("%s: %d characters at most", name, size)}
	}
	return nil
}

// answer [Private]: writes the value, or the error.
func (m *Module) answer(c *gin.Context, value any, err error) {
	c.Header("Cache-Control", "no-store")
	var refused *Error
	switch {
	case errors.As(err, &refused):
		c.JSON(refused.Status, gin.H{"error": refused.Message})
	case err != nil:
		m.config.Logger.Error("repair-api: "+c.Request.Method+" "+c.FullPath(), "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "something went wrong, try again"})
	case value == nil:
		c.Status(http.StatusNoContent)
	default:
		c.JSON(http.StatusOK, value)
	}
}

// body [Private]: reads the JSON body, or answers 400.
func body(c *gin.Context, into any) bool {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 64<<10)
	if err := c.ShouldBindJSON(into); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid JSON body"})
		return false
	}
	return true
}

// handleWarranty [Route]: GET /api/repairs/warranty/:serial
func (m *Module) handleWarranty(c *gin.Context) {
	u, err := m.Unit(c.Request.Context(), c.Param("serial"))
	m.answer(c, gin.H{"serial": u.Serial, "product": u.Product, "warranty_until": u.Until, "warranty": m.covered(u)}, err)
}

// handleTrack [Route]: POST /api/repairs/track
func (m *Module) handleTrack(c *gin.Context) {
	var in struct{ Code, Phone string }
	if body(c, &in) {
		t, err := m.Track(c.Request.Context(), in.Code, in.Phone)
		links := []Link{}
		if err == nil && m.config.Links != nil {
			links = append(links, m.config.Links(c.Request.Context(), t)...)
		}
		m.answer(c, gin.H{"ticket": t, "steps": m.config.Steps, "links": links}, err)
	}
}

// handleAnswer [Route]: POST /api/repairs/answer
func (m *Module) handleAnswer(c *gin.Context) {
	var in struct {
		Code, Phone string
		Price       int64
		Yes         bool
	}
	if body(c, &in) {
		t, err := m.Answer(c.Request.Context(), in.Code, in.Phone, in.Price, in.Yes)
		m.answer(c, t, err)
	}
}

// handleUnits [Route]: GET /api/repairs/admin/units?q=&page=1
func (m *Module) handleUnits(c *gin.Context) {
	page, _ := strconv.Atoi(c.Query("page"))
	units, err := m.Units(c.Request.Context(), c.Query("q"), page)
	m.answer(c, units, err)
}

// handleSaveUnit [Route]: POST /api/repairs/admin/units
func (m *Module) handleSaveUnit(c *gin.Context) {
	var u Unit
	if body(c, &u) {
		u, err := m.SaveUnit(c.Request.Context(), u)
		m.answer(c, u, err)
	}
}

// handleTickets [Route]: GET /api/repairs/admin/tickets?status=&page=1
func (m *Module) handleTickets(c *gin.Context) {
	page, _ := strconv.Atoi(c.Query("page"))
	tickets, err := m.Tickets(c.Request.Context(), c.Query("status"), page)
	m.answer(c, tickets, err)
}

// handleTicket [Route]: GET /api/repairs/admin/tickets/:code
func (m *Module) handleTicket(c *gin.Context) {
	t, err := m.Ticket(c.Request.Context(), c.Param("code"))
	m.answer(c, t, err)
}

// handleOpen [Route]: POST /api/repairs/admin/tickets
func (m *Module) handleOpen(c *gin.Context) {
	var t Ticket
	if body(c, &t) {
		t, err := m.Open(c.Request.Context(), t)
		m.answer(c, t, err)
	}
}

// handleChange [Route]: PUT /api/repairs/admin/tickets/:code
func (m *Module) handleChange(c *gin.Context) {
	var in struct {
		Status, Message, Note *string
		Price, Paid           *int64
	}
	if !body(c, &in) {
		return
	}
	t, err := m.Change(c.Request.Context(), c.Param("code"), func(t *Ticket) error {
		for _, pair := range [][2]*string{{in.Status, &t.Status}, {in.Message, &t.Message}, {in.Note, &t.Note}} {
			if pair[0] != nil {
				*pair[1] = *pair[0]
			}
		}
		if in.Price != nil {
			t.Price = *in.Price
		}
		if in.Paid != nil {
			t.Paid = *in.Paid
		}
		return nil
	})
	m.answer(c, t, err)
}
