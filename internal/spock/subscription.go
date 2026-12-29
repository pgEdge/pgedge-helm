// internal/spock/subscription.go
package spock

import (
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"log/slog"
	"strings"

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

	// Set by Refresh for an existing subscription; Update uses them to fix
	// only what is wrong.
	enabled      bool
	originExists bool
	originIf     string // name of the provider interface the subscription uses
	originDSN    string
	// settingUp is set for an enabled subscription without a data copy whose
	// first step hasn't finished, for example after an earlier run timed out
	// waiting for it. Update waits for it again.
	settingUp bool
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
	// Spock names the subscriber's replication origin after the subscription's
	// slot (spock.subscription.sub_slot_name), and the apply worker fails
	// without it.
	var isEnabled, originExists bool
	var workerStatus string
	err := s.conn.QueryRow(ctx, `
		SELECT s.sub_enabled,
		       EXISTS (SELECT 1 FROM pg_replication_origin o WHERE o.roname = s.sub_slot_name),
		       i.if_name, i.if_dsn,
		       coalesce((SELECT st.status FROM spock.sub_show_status() st
		                  WHERE st.subscription_name = s.sub_name), '')
		  FROM spock.subscription s
		  JOIN spock.node_interface i ON i.if_id = s.sub_origin_if
		 WHERE s.sub_name = $1`,
		s.subName(),
	).Scan(&isEnabled, &originExists, &s.originIf, &s.originDSN, &workerStatus)
	if errors.Is(err, pgx.ErrNoRows) {
		s.status = resource.Status{Exists: false}
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect subscription %s: %w", s.subName(), err)
	}

	s.enabled = isEnabled
	s.originExists = originExists
	// A subscription with a data copy is waited on by its WaitForSyncEvent,
	// and stays initializing while the copy runs.
	s.settingUp = isEnabled && !s.sync && workerStatus == "initializing"
	s.status = subscriptionStatus(isEnabled, originExists, s.originDSN != s.dsn(), s.settingUp)
	if !originExists {
		slog.Warn("subscription is missing its replication origin",
			"sub", s.subName(), "reason", s.status.Reason)
	}
	return nil
}

// subscriptionStatus returns the status of an existing subscription. A
// disabled subscription, one whose replication origin is missing, one whose
// provider connection string is out of date, or one whose first step hasn't
// finished needs an update.
//
// pg_upgrade does not carry Spock's replication origins over, so after an
// in-place major upgrade every subscription on the upgraded node is missing
// its origin, and its apply worker fails with "replication origin ... does
// not exist" until the origin is recreated.
func subscriptionStatus(enabled, originExists, dsnChanged, settingUp bool) resource.Status {
	var reasons []string
	if !enabled {
		reasons = append(reasons, "subscription is disabled")
	}
	if !originExists {
		reasons = append(reasons, "replication origin missing")
	}
	if dsnChanged {
		// For example, a subscription created before the chart verified
		// server certificates, or after the provider's hostname changed.
		reasons = append(reasons, "provider connection string changed")
	}
	if settingUp {
		reasons = append(reasons, "subscription not replicating yet")
	}
	if len(reasons) == 0 {
		return resource.Status{Exists: true}
	}
	return resource.Status{Exists: true, NeedsUpdate: true, Reason: strings.Join(reasons, "; ")}
}

func (s *Subscription) dsn() string {
	return nodeDSN(s.src.Hostname, s.src.HostnamePort(), s.dbName, s.pgedgeUser)
}

func (s *Subscription) Status() resource.Status { return s.status }

func (s *Subscription) Create(ctx context.Context) error {
	// One new subscription at a time; see subscriptionCreateMu.
	subscriptionCreateMu.Lock()
	defer subscriptionCreateMu.Unlock()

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
		// Enabling starts the subscription's first step, as creating it
		// does, so wait for it the same way.
		return waitSubscriptionReplicating(ctx, s.conn, s.subName(), subscriptionReadyTimeout)
	}

	tag, err := tx.Exec(ctx, `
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

	// A subscription with an initial data copy is waited on by its
	// WaitForSyncEvent, since the copy can take long.
	if tag.RowsAffected() == 0 || s.sync {
		return nil
	}
	return waitSubscriptionReplicating(ctx, s.conn, s.subName(), subscriptionReadyTimeout)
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

	var recreatedOrigin, recreatedAt string
	if !s.originExists {
		originName, appliedLSN, err := missingOrigin(ctx, tx, s.subName())
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			// Recreated since Refresh; nothing to do.
		case err != nil:
			return fmt.Errorf("look up replication origin for subscription %s: %w", s.subName(), err)
		default:
			if _, err := tx.Exec(ctx, `SELECT pg_replication_origin_create($1)`, originName); err != nil {
				return fmt.Errorf("create replication origin %s for subscription %s: %w", originName, s.subName(), err)
			}
			// Always advance, even to 0/0: a new origin can reuse the ID of
			// one whose creating transaction rolled back, and inherit the
			// position that transaction set in shared memory.
			if appliedLSN == "" {
				appliedLSN = "0/0"
			}
			_, err := tx.Exec(ctx, `SELECT pg_replication_origin_advance($1, $2::pg_lsn)`, originName, appliedLSN)
			if err != nil {
				return fmt.Errorf("advance replication origin %s to %s: %w", originName, appliedLSN, err)
			}
			// Log where the origin ended up, not the position looked up.
			err = tx.QueryRow(ctx,
				`SELECT coalesce(pg_replication_origin_progress($1, false)::text, '0/0')`,
				originName,
			).Scan(&recreatedAt)
			if err != nil {
				return fmt.Errorf("read back replication origin %s: %w", originName, err)
			}
			recreatedOrigin = originName
		}
	}

	var newIf string
	if s.originDSN != s.dsn() {
		if newIf, err = s.switchInterface(ctx, tx); err != nil {
			return err
		}
	}

	if !s.enabled {
		_, err = tx.Exec(ctx, `SELECT spock.sub_enable($1)`, s.subName())
		if err != nil {
			return fmt.Errorf("enable subscription %s: %w", s.subName(), err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit subscription update %s: %w", s.subName(), err)
	}
	if recreatedOrigin != "" {
		slog.Info("recreated missing replication origin",
			"sub", s.subName(), "origin", recreatedOrigin, "lsn", recreatedAt)
	}
	if !s.enabled {
		slog.Info("enabled subscription", "sub", s.subName())
	}
	if newIf != "" {
		slog.Info("updated subscription connection string", "sub", s.subName(), "interface", newIf)
	}
	if s.settingUp {
		// A subscription a previous run created or enabled but stopped
		// waiting for. Wait the same way, one at a time.
		subscriptionCreateMu.Lock()
		defer subscriptionCreateMu.Unlock()
		return waitSubscriptionReplicating(ctx, s.conn, s.subName(), subscriptionReadyTimeout)
	}
	return nil
}

// switchInterface points the subscription at a new provider interface with
// the current connection string, then drops the old interface. Spock can't
// change an interface's connection string in place.
func (s *Subscription) switchInterface(ctx context.Context, tx pgx.Tx) (string, error) {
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
		return "", fmt.Errorf("add interface %s for %s: %w", ifName, s.subName(), err)
	}
	_, err = tx.Exec(ctx, `SELECT spock.sub_alter_interface($1, $2)`, s.subName(), ifName)
	if err != nil {
		return "", fmt.Errorf("switch %s to interface %s: %w", s.subName(), ifName, err)
	}
	_, err = tx.Exec(ctx, `SELECT spock.node_drop_interface($1, $2)`, s.src.Name, s.originIf)
	if err != nil {
		return "", fmt.Errorf("drop old interface %s for %s: %w", s.originIf, s.subName(), err)
	}
	return ifName, nil
}

// missingOrigin returns a subscription's missing origin name and the LSN to
// recreate it at, or pgx.ErrNoRows if the origin exists. At 0/0 the provider
// would resend changes applied but not yet confirmed, so the position comes
// from spock.progress, which pg_upgrade keeps and which never runs ahead of
// the origin. Spock 6 has no remote_lsn column, hence to_jsonb (empty → 0/0).
// Spock never deletes progress rows, and node ids are name hashes, so a node
// removed and re-added under the same name leaves its old position behind.
// The position is used only if it was applied after the subscription was
// created; otherwise restoring it could skip the new node's changes.
func missingOrigin(ctx context.Context, tx pgx.Tx, subName string) (originName, appliedLSN string, err error) {
	err = tx.QueryRow(ctx, `
		SELECT s.sub_slot_name::text,
		       coalesce((
		         SELECT (to_jsonb(p) ->> 'remote_lsn')
		           FROM spock.progress p
		          WHERE p.node_id = s.sub_target
		            AND p.remote_node_id = s.sub_origin
		            AND (to_jsonb(p) ->> 'remote_lsn')::pg_lsn > '0/0'::pg_lsn
		            AND p.remote_commit_ts >= s.sub_created_at
		       ), '')
		  FROM spock.subscription s
		 WHERE s.sub_name = $1
		   AND NOT EXISTS (SELECT 1 FROM pg_replication_origin o WHERE o.roname = s.sub_slot_name)`,
		subName,
	).Scan(&originName, &appliedLSN)
	return originName, appliedLSN, err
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
