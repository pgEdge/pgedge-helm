// internal/spock/subscription.go
package spock

import (
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/pgEdge/pgedge-helm/internal/config"
	"github.com/pgEdge/pgedge-helm/internal/resource"
)

// Subscription manages a Spock subscription between two nodes.
// Executes on the subscriber (dst) node's connection.
type Subscription struct {
	src        config.Node
	dst        config.Node
	dbName     string
	pgedgeUser string
	slotName   string // provider-side slot name, as Spock generates it
	sync       bool
	conn       *pgxpool.Pool // dst node's connection
	status     resource.Status
	extraDeps  []resource.Identifier

	// Set by Refresh for an existing subscription.
	enabled   bool
	originIf  string // name of the provider interface the subscription uses
	originDSN string
}

func NewSubscription(src, dst config.Node, dbName, pgedgeUser, slotName string, sync bool, conn *pgxpool.Pool, extraDeps ...resource.Identifier) *Subscription {
	return &Subscription{
		src:        src,
		dst:        dst,
		dbName:     dbName,
		pgedgeUser: pgedgeUser,
		slotName:   slotName,
		sync:       sync,
		conn:       conn,
		extraDeps:  extraDeps,
	}
}

func (s *Subscription) subName() string {
	return spockSubName(s.src.Name, s.dst.Name)
}

func (s *Subscription) Identifier() resource.Identifier {
	return resource.Identifier{Type: ResourceTypeSubscription, ID: s.subName()}
}

func (s *Subscription) replicationSlotName() string {
	return s.slotName
}

func (s *Subscription) Dependencies() []resource.Identifier {
	deps := []resource.Identifier{
		{Type: ResourceTypeNode, ID: s.src.Name},
		{Type: ResourceTypeNode, ID: s.dst.Name},
		{Type: ResourceTypeReplicationSlot, ID: s.replicationSlotName()},
	}
	return append(deps, s.extraDeps...)
}

func (s *Subscription) Refresh(ctx context.Context) error {
	var subExists bool
	err := s.conn.QueryRow(ctx,
		"SELECT EXISTS(SELECT 1 FROM spock.subscription WHERE sub_name = $1)",
		s.subName(),
	).Scan(&subExists)
	if err != nil {
		return fmt.Errorf("inspect subscription %s: %w", s.subName(), err)
	}

	if !subExists {
		s.status = resource.Status{Exists: false}
		return nil
	}

	err = s.conn.QueryRow(ctx, `
		SELECT s.sub_enabled, i.if_name, i.if_dsn
		FROM spock.subscription s
		JOIN spock.node_interface i ON i.if_id = s.sub_origin_if
		WHERE s.sub_name = $1`,
		s.subName(),
	).Scan(&s.enabled, &s.originIf, &s.originDSN)
	if err != nil {
		return fmt.Errorf("inspect subscription %s: %w", s.subName(), err)
	}

	switch {
	case !s.enabled:
		// A disabled subscription that should be enabled triggers an update.
		s.status = resource.Status{Exists: true, NeedsUpdate: true, Reason: "subscription is disabled"}
	case s.originDSN != s.dsn():
		// For example, a subscription created before the chart verified
		// server certificates, or after the provider's hostname changed.
		s.status = resource.Status{Exists: true, NeedsUpdate: true, Reason: "provider connection string changed"}
	default:
		s.status = resource.Status{Exists: true}
	}
	return nil
}

func (s *Subscription) dsn() string {
	return nodeDSN(s.src.Hostname, s.dbName, s.pgedgeUser)
}

func (s *Subscription) Status() resource.Status { return s.status }

func (s *Subscription) Create(ctx context.Context) error {
	tx, err := s.conn.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin tx for subscription %s: %w", s.subName(), err)
	}
	defer tx.Rollback(ctx)

	dsn := s.dsn()

	_, err = tx.Exec(ctx, `SELECT spock.repair_mode('True')`)
	if err != nil {
		return fmt.Errorf("repair mode for subscription %s: %w", s.subName(), err)
	}

	// Check if the subscription already exists (e.g. created disabled by populate).
	// If it exists and we want it enabled, enable it instead of recreating.
	var existsDisabled bool
	err = tx.QueryRow(ctx,
		"SELECT EXISTS(SELECT 1 FROM spock.subscription WHERE sub_name = $1 AND NOT sub_enabled)",
		s.subName(),
	).Scan(&existsDisabled)
	if err != nil {
		return fmt.Errorf("check disabled subscription %s: %w", s.subName(), err)
	}

	if existsDisabled {
		_, err = tx.Exec(ctx, `SELECT spock.sub_enable($1)`, s.subName())
		if err != nil {
			return fmt.Errorf("enable subscription %s: %w", s.subName(), err)
		}
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("commit enable subscription %s: %w", s.subName(), err)
		}
		slog.Info("enabled existing disabled subscription", "sub", s.subName())
		return nil
	}

	_, err = tx.Exec(ctx, `
		SELECT spock.sub_create(
			subscription_name := $1,
			provider_dsn := $2,
			replication_sets := '{default, default_insert_only, ddl_sql}',
			synchronize_structure := $3,
			synchronize_data := $4,
			forward_origins := '{}',
			apply_delay := '0',
			enabled := 'true'
		)
		WHERE $1 NOT IN (SELECT sub_name FROM spock.subscription)
	`, s.subName(), dsn, s.sync, s.sync)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == pgCodeDuplicateObject {
			slog.Info("subscription already exists", "sub", s.subName())
			return nil
		}
		return fmt.Errorf("create subscription %s: %w", s.subName(), err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit subscription %s: %w", s.subName(), err)
	}
	msg := "created subscription"
	if s.sync {
		msg += " (with initial sync)"
	}
	slog.Info(msg, "sub", s.subName())
	return nil
}

func (s *Subscription) Update(ctx context.Context) error {
	tx, err := s.conn.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin tx for subscription update %s: %w", s.subName(), err)
	}
	defer tx.Rollback(ctx)

	_, err = tx.Exec(ctx, `SELECT spock.repair_mode('True')`)
	if err != nil {
		return fmt.Errorf("repair mode for subscription update %s: %w", s.subName(), err)
	}

	if s.originDSN != s.dsn() {
		if err := s.switchInterface(ctx, tx); err != nil {
			return err
		}
	}

	if !s.enabled {
		_, err = tx.Exec(ctx, `SELECT spock.sub_enable($1)`, s.subName())
		if err != nil {
			return fmt.Errorf("enable subscription %s: %w", s.subName(), err)
		}
		slog.Info("enabled subscription", "sub", s.subName())
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit subscription update %s: %w", s.subName(), err)
	}
	return nil
}

// switchInterface points the subscription at a new provider interface with
// the current connection string, then drops the old interface. Spock can't
// change an interface's connection string in place.
func (s *Subscription) switchInterface(ctx context.Context, tx pgx.Tx) error {
	dsn := s.dsn()
	ifName := fmt.Sprintf("if_%08x", crc32.ChecksumIEEE([]byte(dsn)))

	_, err := tx.Exec(ctx, `
		SELECT spock.node_add_interface($1, $2, $3)
		WHERE NOT EXISTS (
			SELECT 1 FROM spock.node_interface i
			JOIN spock.node n ON n.node_id = i.if_nodeid
			WHERE n.node_name = $1 AND i.if_name = $2
		)`, s.src.Name, ifName, dsn)
	if err != nil {
		return fmt.Errorf("add interface %s for %s: %w", ifName, s.subName(), err)
	}
	_, err = tx.Exec(ctx, `SELECT spock.sub_alter_interface($1, $2)`, s.subName(), ifName)
	if err != nil {
		return fmt.Errorf("switch %s to interface %s: %w", s.subName(), ifName, err)
	}
	_, err = tx.Exec(ctx, `SELECT spock.node_drop_interface($1, $2)`, s.src.Name, s.originIf)
	if err != nil {
		return fmt.Errorf("drop old interface %s for %s: %w", s.originIf, s.subName(), err)
	}
	slog.Info("updated subscription connection string", "sub", s.subName(), "interface", ifName)
	return nil
}

func (s *Subscription) Delete(ctx context.Context) error {
	tx, err := s.conn.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin delete tx for %s: %w", s.subName(), err)
	}
	defer tx.Rollback(ctx)

	_, err = tx.Exec(ctx, `SELECT spock.repair_mode('True')`)
	if err != nil {
		return fmt.Errorf("repair mode for drop %s: %w", s.subName(), err)
	}

	_, err = tx.Exec(ctx, `SELECT spock.sub_drop($1, true)`, s.subName())
	if err != nil {
		return fmt.Errorf("drop subscription %s: %w", s.subName(), err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit drop subscription %s: %w", s.subName(), err)
	}
	slog.Info("dropped subscription", "sub", s.subName())
	return nil
}
