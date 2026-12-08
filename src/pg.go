package main

import (
	"context"
	"net"
	"net/url"

	"github.com/jackc/pgx/v5"
)

// PG - ленивое подключение к PostgreSQL по параметрам PG* из env.txt.
type PG struct {
	cfg  map[string]string
	db   string
	tun  *Tunnel // nil - прямое подключение
	conn *pgx.Conn
}

// NewPG подключается к БД PGDATABASE (через SSH-туннель tun, если он не nil).
func NewPG(cfg map[string]string, tun *Tunnel) *PG {
	return &PG{cfg: cfg, db: cfg["PGDATABASE"], tun: tun}
}

// NewPGDatabase подключается к другой БД на том же сервере (те же PGHOST, PGPORT, PGUSER, PGPASSWORD).
func NewPGDatabase(cfg map[string]string, database string, tun *Tunnel) *PG {
	return &PG{cfg: cfg, db: database, tun: tun}
}

func (p *PG) Database() string { return p.db }

func (p *PG) Conn(ctx context.Context) (*pgx.Conn, error) {
	if p.conn != nil && !p.conn.IsClosed() {
		return p.conn, nil
	}
	host := firstNonEmpty(p.cfg["PGHOST"], p.cfg["PGHOSTADDR"])
	u := url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(p.cfg["PGUSER"], p.cfg["PGPASSWORD"]),
		Host:     net.JoinHostPort(host, firstNonEmpty(p.cfg["PGPORT"], "5432")),
		Path:     "/" + p.db,
		RawQuery: "connect_timeout=10&application_name=cleanerGS",
	}
	pc, err := pgx.ParseConfig(u.String())
	if err != nil {
		return nil, &SourceCheckError{"некорректные параметры подключения к PostgreSQL: " + err.Error()}
	}
	if p.tun != nil {
		// имя сервера БД разрешает и открывает SSH-сервер, а не эта машина
		pc.LookupFunc = func(_ context.Context, host string) ([]string, error) { return []string{host}, nil }
		pc.DialFunc = func(ctx context.Context, _, addr string) (net.Conn, error) {
			local, err := p.tun.Local(addr)
			if err != nil {
				return nil, err
			}
			return (&net.Dialer{}).DialContext(ctx, "tcp", local)
		}
	}
	conn, err := pgx.ConnectConfig(ctx, pc)
	if err != nil {
		return nil, &SourceCheckError{"не удалось подключиться к PostgreSQL (БД " + p.db + "): " + err.Error()}
	}
	p.conn = conn
	return conn, nil
}

func (p *PG) Close() {
	if p.conn != nil {
		p.conn.Close(context.Background())
	}
}
