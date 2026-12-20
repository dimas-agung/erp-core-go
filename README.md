# ERP Core Go (`github.com/dimas-agung/erp-core-go`)

`erp-core-go` adalah **core kernel / orchestrator** untuk arsitektur **Modular Monolith** pada sistem ERP berbasis Go. Package ini dirancang untuk di-import oleh:
1. **Modul-modul ERP** (seperti `inventory`, `sales`, `purchasing`, `accounting`, dll.) agar setiap modul memiliki kontrak yang seragam.
2. **Aplikasi utama (`main`)** untuk menyatukan seluruh modul, menjalankan migrasi database, menghubungkan komunikasi event antar modul, dan mengekspos HTTP routes dalam satu server.

> [!WARNING]
> **Catatan Kompilasi pada `core.go`:**
> Pada `core.go` baris 1–2 saat ini terdapat dua deklarasi package (`package erpcorego1` dan `package core`). Sebelum di-build atau di-import oleh modul lain, hapus baris `package erpcorego1` sehingga hanya tersisa `package core`.

---

## 1. Alur Kerja (Lifecycle & Arsitektur)

Secara garis besar, siklus hidup aplikasi yang menggunakan `erp-core-go` terdiri dari 4 fase: **Init → Register → Boot → Runtime**.

```mermaid
flowchart TD
    A["1. Init DB Pool (pgxpool.Pool)"] --> B["2. core.NewApp(db)"]
    B --> C["3. app.Use(modulA), app.Use(modulB), ..."]
    C --> D["4. app.Boot(ctx)"]
    D --> E{"Loop setiap modul"}
    E --> F["m.Migrate(ctx, app.DB)"]
    F --> G["m.RegisterEvents(app.Bus, app.DB)"]
    G --> H["m.RegisterRoutes(app.Mux, app)"]
    H --> E
    E -->|Selesai| I["5. http.ListenAndServe(':8080', app.Mux)"]
```

### Alur Komunikasi Antar Modul (Event-Driven)

Agar modul tidak saling bergantung secara langsung (*loose coupling*), komunikasi antar modul dilakukan melalui `EventBus`:

```mermaid
sequenceDiagram
    participant Client as HTTP Client
    participant Mux as App.Mux (http.ServeMux)
    participant Sales as Modul Sales
    participant Bus as App.Bus (EventBus)
    participant Inv as Modul Inventory

    Note over Sales,Inv: Saat app.Boot(ctx)
    Inv->>Bus: Subscribe("order.created", handleStockReduction)

    Note over Client,Inv: Saat Runtime (HTTP Request)
    Client->>Mux: POST /sales/orders
    Mux->>Sales: Handler CreateOrder
    Sales->>Bus: Publish(ctx, "order.created", payload)
    Bus->>Inv: Panggil handleStockReduction(ctx, payload)
    Inv-->>Bus: return nil / error
    Bus-->>Sales: return nil / error
    Sales-->>Client: HTTP 201 Created
```

---

## 2. Penjelasan Setiap Tipe & Function di `core.go`

### A. Kontrak Modul (`Module` Interface)

Interface `Module` adalah kontrak wajib yang harus diimplementasikan oleh setiap modul ERP agar bisa didaftarkan ke `App`.

```go
type Module interface {
	Name() string
	Migrate(ctx context.Context, db *pgxpool.Pool) error
	RegisterRoutes(mux *http.ServeMux, app *App)
	RegisterEvents(bus *EventBus, db *pgxpool.Pool)
}
```

| Method | Fungsi |
| :--- | :--- |
| `Name() string` | Mengembalikan nama unik modul (misal: `"sales"`, `"inventory"`). Berguna untuk identifikasi, logging, atau debugging. |
| `Migrate(ctx, db) error` | Menjalankan migrasi tabel/skema database milik modul tersebut menggunakan koneksi `pgxpool.Pool`. Jika mengembalikan error, proses `Boot` akan langsung berhenti. |
| `RegisterRoutes(mux, app)` | Mendaftarkan endpoint HTTP milik modul ke `http.ServeMux` milik `App`. Parameter `app` diberikan agar handler modul bisa mengakses `app.DB` dan `app.Bus`. |
| `RegisterEvents(bus, db)` | Mendaftarkan *event listener* (`bus.Subscribe(...)`) untuk mendengarkan event dari modul lain. |

---

### B. Event System (`EventHandler` & `EventBus`)

Sistem event internal berbasis in-memory yang aman untuk akses konkurensi (*thread-safe*).

#### 1. `EventHandler`
```go
type EventHandler func(ctx context.Context, payload any) error
```
- Tipe fungsi callback yang akan dipanggil ketika sebuah event di-publish.
- `ctx`: Context dari pemanggil (bisa membawa timeout, cancellation, atau request context).
- `payload`: Data event bertipe `any` (umumnya berupa struct DTO/event yang disepakati, perlu di-*type assertion* di sisi subscriber).

#### 2. `EventBus` & `NewEventBus()`
```go
type EventBus struct {
	mu       sync.RWMutex
	handlers map[string][]EventHandler
}

func NewEventBus() *EventBus
```
- Menyimpan daftar handler berdasarkan nama `topic` (`map[string][]EventHandler`).
- Menggunakan `sync.RWMutex` agar aman saat banyak goroutine membaca (`Publish`) atau menulis (`Subscribe`).
- `NewEventBus()` adalah konstruktor untuk membuat instance `EventBus` dengan map yang sudah diinisialisasi.

#### 3. `(b *EventBus) Subscribe(topic string, h EventHandler)`
- Mendaftarkan fungsi `h` ke dalam slice handler untuk `topic` tertentu.
- Menggunakan `b.mu.Lock()` (write lock) agar aman dari *race condition* saat registrasi.
- Satu `topic` bisa memiliki lebih dari satu subscriber; semuanya akan dipanggil berurutan sesuai urutan pendaftaran.

#### 4. `(b *EventBus) Publish(ctx context.Context, topic string, payload any) error`
- Mengirimkan event ke semua handler yang terdaftar pada `topic`.
- Menggunakan `b.mu.RLock()` (read lock) saat mengambil daftar handler, lalu langsung `RUnlock()` sebelum mengeksekusi handler (mencegah deadlock jika handler juga memanggil `Publish`/`Subscribe`).
- **Synchronous & Fail-Fast:** Handler dijalankan satu per satu secara berurutan. Jika ada satu handler yang mengembalikan `error`, eksekusi berhenti dan `Publish` langsung mengembalikan error tersebut.

---

### C. Orchestrator Aplikasi (`App`)

`App` adalah wadah utama yang menyatukan koneksi database, HTTP router, event bus, dan daftar modul.

```go
type App struct {
	DB      *pgxpool.Pool
	Mux     *http.ServeMux
	Bus     *EventBus
	modules []Module
}
```

#### 1. `NewApp(db *pgxpool.Pool) *App`
- Membuat instance `App` baru dengan menyuntikkan koneksi PostgreSQL (`db`).
- Otomatis menginisialisasi `Mux` (`http.NewServeMux()`) dan `Bus` (`NewEventBus()`).

#### 2. `(a *App) Use(m Module)`
- Menambahkan modul `m` ke dalam slice `a.modules`.
- **Catatan urutan:** Modul akan dieksekusi saat `Boot` sesuai urutan pemanggilan `Use()`. Jika modul A membutuhkan tabel database milik modul B saat migrasi, pastikan modul B didaftarkan lebih dulu.

#### 3. `(a *App) Boot(ctx context.Context) error`
- Menginisialisasi seluruh modul yang sudah didaftarkan via `Use()` secara berurutan:
  1. Memanggil `m.Migrate(ctx, a.DB)` — jika error, langsung return `err` dan menghentikan proses boot.
  2. Memanggil `m.RegisterEvents(a.Bus, a.DB)` — mendaftarkan listener event modul.
  3. Memanggil `m.RegisterRoutes(a.Mux, a)` — mendaftarkan endpoint HTTP modul.
- Jika semua modul berhasil melewati tahap ini, `Boot` mengembalikan `nil` dan `app.Mux` siap digunakan oleh HTTP server.

---

## 3. Cara Pengaplikasian di Modul ERP Lain

### Skenario: Struktur Multi-Repository / Lokal Development

Misalkan Anda memiliki:
- `erp-core-go` (repo core ini)
- `erp-module-inventory` (repo modul inventory)
- `erp-module-sales` (repo modul sales)
- `erp-app` (aplikasi utama yang menggabungkan semuanya)

Jika masih dalam tahap development lokal (belum di-push ke GitHub), tambahkan `replace` di `go.mod` milik modul atau aplikasi utama:

```go
require (
	github.com/dimas-agung/erp-core-go v0.0.0
)

replace github.com/dimas-agung/erp-core-go => ../erp-core-go-1
```

---

### Langkah 1: Membuat Modul ERP (Contoh: Modul `inventory`)

Buat struct yang mengimplementasikan seluruh method pada `core.Module`:

```go
package inventory

import (
	"context"
	"fmt"
	"net/http"

	core "github.com/dimas-agung/erp-core-go"
	"github.com/jackc/pgx/v5/pgxpool"
)

type InventoryModule struct{}

func NewModule() *InventoryModule {
	return &InventoryModule{}
}

func (m *InventoryModule) Name() string {
	return "inventory"
}

func (m *InventoryModule) Migrate(ctx context.Context, db *pgxpool.Pool) error {
	_, err := db.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS inventory_items (
			id SERIAL PRIMARY KEY,
			sku TEXT UNIQUE NOT NULL,
			stock INT NOT NULL DEFAULT 0
		);
	`)
	return err
}

func (m *InventoryModule) RegisterEvents(bus *core.EventBus, db *pgxpool.Pool) {
	// Mendengarkan event dari modul sales
	bus.Subscribe("sales.order_created", func(ctx context.Context, payload any) error {
		data, ok := payload.(map[string]any)
		if !ok {
			return fmt.Errorf("invalid payload for sales.order_created")
		}

		sku := data["sku"].(string)
		qty := data["qty"].(int)

		_, err := db.Exec(ctx,
			`UPDATE inventory_items SET stock = stock - $1 WHERE sku = $2`,
			qty, sku,
		)
		return err
	})
}

func (m *InventoryModule) RegisterRoutes(mux *http.ServeMux, app *core.App) {
	mux.HandleFunc("GET /inventory/items", func(w http.ResponseWriter, r *http.Request) {
		// Gunakan app.DB untuk query ke database
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("List inventory items"))
	})
}
```

---

### Langkah 2: Membuat Modul Lain yang Mem-publish Event (Contoh: Modul `sales`)

Modul `sales` tidak perlu meng-import modul `inventory`. Cukup publish event ke `app.Bus`:

```go
package sales

import (
	"context"
	"net/http"

	core "github.com/dimas-agung/erp-core-go"
	"github.com/jackc/pgx/v5/pgxpool"
)

type SalesModule struct{}

func NewModule() *SalesModule {
	return &SalesModule{}
}

func (m *SalesModule) Name() string {
	return "sales"
}

func (m *SalesModule) Migrate(ctx context.Context, db *pgxpool.Pool) error {
	_, err := db.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS sales_orders (
			id SERIAL PRIMARY KEY,
			sku TEXT NOT NULL,
			qty INT NOT NULL
		);
	`)
	return err
}

func (m *SalesModule) RegisterEvents(bus *core.EventBus, db *pgxpool.Pool) {
	// Tidak ada event yang di-subscribe oleh modul sales
}

func (m *SalesModule) RegisterRoutes(mux *http.ServeMux, app *core.App) {
	mux.HandleFunc("POST /sales/orders", func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()

		// 1. Simpan order ke DB (contoh statis)
		_, err := app.DB.Exec(ctx, `INSERT INTO sales_orders (sku, qty) VALUES ($1, $2)`, "SKU-001", 2)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		// 2. Publish event ke EventBus agar modul lain (misal inventory) bereaksi
		err = app.Bus.Publish(ctx, "sales.order_created", map[string]any{
			"sku": "SKU-001",
			"qty": 2,
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		w.WriteHeader(http.StatusCreated)
		w.Write([]byte("Order created & stock updated"))
	})
}
```

---

### Langkah 3: Merakit Semua Modul di Aplikasi Utama (`main.go`)

```go
package main

import (
	"context"
	"log"
	"net/http"
	"os"

	core "github.com/dimas-agung/erp-core-go"
	"github.com/jackc/pgx/v5/pgxpool"

	// Import modul-modul ERP Anda
	"example.com/erp-app/modules/inventory"
	"example.com/erp-app/modules/sales"
)

func main() {
	ctx := context.Background()

	// 1. Buat koneksi pool PostgreSQL
	dbPool, err := pgxpool.New(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		log.Fatalf("gagal koneksi ke database: %v", err)
	}
	defer dbPool.Close()

	// 2. Inisialisasi Core App
	app := core.NewApp(dbPool)

	// 3. Daftarkan semua modul
	app.Use(inventory.NewModule())
	app.Use(sales.NewModule())

	// 4. Boot seluruh modul (Migrate -> RegisterEvents -> RegisterRoutes)
	if err := app.Boot(ctx); err != nil {
		log.Fatalf("gagal boot aplikasi: %v", err)
	}

	// 5. Jalankan HTTP Server menggunakan app.Mux
	log.Println("ERP Server berjalan di :8080")
	if err := http.ListenAndServe(":8080", app.Mux); err != nil {
		log.Fatalf("server error: %v", err)
	}
}
```

---

## 4. Ringkasan Hal Penting Saat Pengembangan

1. **Perbaiki deklarasi package di `core.go`**: Pastikan baris `package erpcorego1` dihapus agar file hanya memiliki satu deklarasi `package core`.
2. **Synchronous Event Execution**: `Bus.Publish` berjalan secara *synchronous*. Jika salah satu subscriber gagal dan mengembalikan error, `Publish` langsung berhenti dan mengembalikan error tersebut ke pemanggil.
3. **Hindari Circular Dependency**: Modul tidak perlu saling import. Gunakan nama topik event yang jelas (misal `"<modul>.<aksi>"` seperti `"sales.order_created"`) dan tipe payload yang disepakati (bisa ditaruh di package contract/events terpisah jika payload sudah kompleks).
4. **Routing Go 1.22+**: `core.go` menggunakan `http.ServeMux` standar Go. Karena `go.mod` menggunakan Go 1.27, Anda bisa langsung memakai pola method routing seperti `"GET /inventory/items"` atau `"POST /sales/orders"`.
