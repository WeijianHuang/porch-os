package postgres

import (
	"context"
	"errors"
	"time"

	"github.com/Masterminds/squirrel"
	apierrors "github.com/WeijianHuang/porch-os/internal/platform/errors"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Room is a flat shop-scoped DTO: no embedded entity graph (ADR-0002 / ADR-0011).
// Floor is a scalar column; there is no floors table or floor_id.
type Room struct {
	PublicID  string    `json:"public_id"`
	Floor     int       `json:"floor"`
	Code      string    `json:"code"`
	Name      string    `json:"name"`
	Status    string    `json:"status"`
	RoomType  string    `json:"room_type"`
	RoomState string    `json:"room_state"`
	Pinned    bool      `json:"pinned"`
	Occupied  bool      `json:"occupied"`
	Version   int       `json:"version"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	ID        int64     `json:"-"`
}

// roomCols projects occupied at read time from unresolved orders (ADR-0029),
// never stored on rooms. The correlated EXISTS short-circuits on one-room-many-
// orders and uses idx_orders_shop_room; unsettled statuses follow ADR-0028.
const roomCols = `r.public_id::text, r.floor, r.code, r.name, r.status,
	r.room_type, r.room_state, r.pinned,
	EXISTS (SELECT 1 FROM orders o
		WHERE o.shop_id = r.shop_id AND o.room_id = r.id
		  AND o.status IN ('draft','open','pending_payment')) AS occupied,
	r.version, r.created_at, r.updated_at, r.id`

func scanRoom(row pgx.Row) (Room, error) {
	var v Room
	err := row.Scan(&v.PublicID, &v.Floor, &v.Code, &v.Name, &v.Status,
		&v.RoomType, &v.RoomState, &v.Pinned, &v.Occupied,
		&v.Version, &v.CreatedAt, &v.UpdatedAt, &v.ID)
	v.CreatedAt, v.UpdatedAt = utc(v.CreatedAt), utc(v.UpdatedAt)
	return v, err
}

func (s *Store) ListRooms(ctx context.Context, q DBTX, shopID int64) ([]Room, error) {
	if q == nil {
		q = s.Pool
	}
	b := squirrel.Select(roomCols).From("rooms r").
		Where(squirrel.Eq{"r.shop_id": shopID}).
		OrderBy("r.floor DESC", "r.code ASC").PlaceholderFormat(squirrel.Dollar)
	sql, args, err := b.ToSql()
	if err != nil {
		return nil, err
	}
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Room, 0)
	for rows.Next() {
		v, err := scanRoom(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *Store) RoomByPublicID(ctx context.Context, q DBTX, shopID int64, publicID string) (Room, error) {
	if q == nil {
		q = s.Pool
	}
	return scanRoom(q.QueryRow(ctx,
		`SELECT `+roomCols+` FROM rooms r WHERE r.shop_id=$1 AND r.public_id::text=$2`, shopID, publicID))
}

func (s *Store) CreateRoom(ctx context.Context, tx pgx.Tx, shopID int64, floor int, code, name string, roomType string) (Room, error) {
	var id int64
	if err := tx.QueryRow(ctx,
		`INSERT INTO rooms (shop_id,floor,code,name,room_type) VALUES ($1,$2,$3,$4,$5) RETURNING id`,
		shopID, floor, code, name, roomType).Scan(&id); err != nil {
		return Room{}, err
	}
	return scanRoom(tx.QueryRow(ctx, `SELECT `+roomCols+` FROM rooms r WHERE r.id=$1`, id))
}

func (s *Store) UpdateRoom(
	ctx context.Context,
	tx pgx.Tx,
	shopID, id int64,
	floor int, code, name, status, roomType, roomState string,
	pinned bool,
	version int,
) (Room, error) {
	tag, err := tx.Exec(ctx, `
		UPDATE rooms SET floor=$3, code=$4, name=$5, status=$6, room_type=$7, room_state=$8, pinned=$9,
			version=version+1, updated_at=now()
		WHERE id=$1 AND shop_id=$2 AND version=$10`,
		id, shopID, floor, code, name, status, roomType, roomState, pinned, version)
	if err != nil {
		return Room{}, err
	}
	if tag.RowsAffected() == 0 {
		return Room{}, pgx.ErrNoRows
	}
	return scanRoom(tx.QueryRow(ctx, `SELECT `+roomCols+` FROM rooms r WHERE r.id=$1`, id))
}

func (s *Store) DeleteRoom(ctx context.Context, tx pgx.Tx, shopID, id int64) error {
	tag, err := tx.Exec(ctx, `DELETE FROM rooms WHERE id=$1 AND shop_id=$2`, id, shopID)
	if err != nil {
		// A room referenced by historical orders cannot be deleted: the FK is
		// RESTRICT by design, so surface a business conflict (ADR-0022).
		var pg *pgconn.PgError
		if errors.As(err, &pg) && pg.Code == "23503" {
			return apierrors.New("ROOM_IN_USE", "房间已被订单引用，不能删除")
		}
		return err
	}
	if tag.RowsAffected() == 0 {
		return apierrors.NotFound
	}
	return nil
}
