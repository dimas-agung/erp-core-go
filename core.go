package core

import (
	"context"
	"net/http"
	"sync"

	"github.com/jackc/pgx/v5/pgxpool"
)

type Module interface {
	Name() string
	Migrate(ctx context.Context, db *pgxpool.Pool) error
	RegisterRoutes(mux *http.ServeMux, app *App)
	RegisterEvents(bus *EventBus, db *pgxpool.Pool)
}

type EventHandler func(ctx context.Context, payload any) error

type EventBus struct {
	mu       sync.RWMutex
	handlers map[string][]EventHandler
}

func NewEventBus() *EventBus {
	return &EventBus{handlers: make(map[string][]EventHandler)}
}

func (b *EventBus) Subscribe(topic string, h EventHandler) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.handlers[topic] = append(b.handlers[topic], h)
}

func (b *EventBus) Publish(ctx context.Context, topic string, payload any) error {
	b.mu.RLock()
	list := b.handlers[topic]
	b.mu.RUnlock()

	for _, h := range list {
		if err := h(ctx, payload); err != nil {
			return err
		}
	}
	return nil
}

type App struct {
	DB      *pgxpool.Pool
	Mux     *http.ServeMux
	Bus     *EventBus
	modules []Module
}

func NewApp(db *pgxpool.Pool) *App {
	return &App{
		DB:  db,
		Mux: http.NewServeMux(),
		Bus: NewEventBus(),
	}
}

func (a *App) Use(m Module) {
	a.modules = append(a.modules, m)
}

func (a *App) Boot(ctx context.Context) error {
	for _, m := range a.modules {
		if err := m.Migrate(ctx, a.DB); err != nil {
			return err
		}
		m.RegisterEvents(a.Bus, a.DB)
		m.RegisterRoutes(a.Mux, a)
	}
	return nil
}
