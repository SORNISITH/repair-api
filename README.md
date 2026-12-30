# repair-api: Warranty and repairs for a shop

**[Example](https://sornisith.github.io/example/repair-api)**

Save the serial numbers you sell, let customers check their warranty, and show them the state of a repair with a code and their phone number. Works with SQLite, PostgreSQL and MySQL.

## Configuration

```go
repairs := repairapi.New(repairapi.Config{Router: r, DB: db.DB, Dialect: string(db.Dialect), Admin: perms.Require("repairs", "manage")})
err := repairs.Init()
```

### Config

| Field | Type | Default |
| --- | --- | --- |
| `DB` | `*sql.DB` | required |
| `Router` | `gin.IRouter` | none = no routes |
| `Dialect` | `string` | `"sqlite"`, `"postgres"`, `"mysql"` |
| `TablePrefix` | `string` | `"nz_repair_"` |
| `Prefix` | `string` | `"/api/repairs"` |
| `Steps` | `[]string` | `repairapi.DefaultSteps()` |
| `TimeZone` | `*time.Location` | `time.Local` |
| `OnChange` | `func(ctx, ticket Ticket)` | none; send an SMS or a Telegram message |
| `Links` | `func(ctx, ticket Ticket) []Link` | none; buttons for the customer: pay, Telegram |
| `UI` | `Frontend` | none; `repairui.New(repairui.Config{})` |
| `Limit` | `gin.HandlerFunc` | `guardapi.Limit(6, 10)` |
| `Admin` | `gin.HandlerFunc` | none = no admin routes |
| `Logger` | `*slog.Logger` | `slog.Default()` |

## Custom

```go
repairapi.Config{
	Steps:    []string{"received", "repairing", "ready", "returned"}, // first = new, last = closed
	OnChange: func(ctx context.Context, t repairapi.Ticket) { sendSMS(t.Phone, "Repair "+t.Code+": "+t.Status) },
}
```

## API

- `repairapi.New(config Config) *Module`, `(m *Module) Init() error`
- `SaveUnit(ctx, Unit) (Unit, error)`, `Unit(ctx, serial)`, `Units(ctx, search, page)`
- `Open(ctx, Ticket) (Ticket, error)`, `Ticket(ctx, code)`, `Tickets(ctx, status, page)`
- `Change(ctx, code, func(t *Ticket) error) (Ticket, error)`, `Track(ctx, code, phone)`, `Answer(ctx, code, phone, price, yes)`

## Endpoints

| Method | Path | Returns |
| --- | --- | --- |
| `GET` | `/api/repairs/warranty/:serial` | `{"product": "", "warranty_until": "2026-12-31", "warranty": true}` |
| `POST` | `/api/repairs/track` `{"code": "", "phone": ""}` | ticket and all steps |
| `POST` | `/api/repairs/answer` `{"code": "", "phone": "", "price": 2500, "yes": true}` | ticket; `409` the price has changed |
| `GET` `POST` | `/api/repairs/admin/units?q=&page=` | units / unit |
| `GET` `POST` | `/api/repairs/admin/tickets?status=&page=` | tickets / new ticket |
| `PUT` | `/api/repairs/admin/tickets/:code` `{"status": "", "price": 0, "message": "", "note": ""}` | ticket; `409` someone else changed it |

## Limits

- Anyone who knows a serial number sees product and warranty, not the buyer.
- `note` is only for the shop, `message` is for the customer.
- `+855 12 345 678` and `012 345 678` are the same phone; other countries: use the same form each time.
