package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	_ "github.com/jackc/pgx/v5/stdlib"

	"weathertracker/internal/domain"
)

func Open(ctx context.Context, dsn string) (*sql.DB, error) {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, fmt.Errorf("open postgres: %w", err)
	}
	db.SetMaxOpenConns(25)
	db.SetMaxIdleConns(10)
	db.SetConnMaxLifetime(5 * time.Minute)

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping postgres: %w", err)
	}
	return db, nil
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

type UserStore struct {
	db *sql.DB
}

func NewUserStore(db *sql.DB) *UserStore {
	return &UserStore{db: db}
}

func (s *UserStore) Create(ctx context.Context, u domain.User) (domain.User, error) {
	email := strings.ToLower(strings.TrimSpace(u.Email))
	if u.CreatedAt.IsZero() {
		u.CreatedAt = time.Now().UTC()
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO users (id, email, password_hash, created_at) VALUES ($1, $2, $3, $4)`,
		u.ID, email, u.PasswordHash, u.CreatedAt,
	)
	if err != nil {
		if isUniqueViolation(err) {
			return domain.User{}, fmt.Errorf("%w: email %q", domain.ErrConflict, u.Email)
		}
		return domain.User{}, fmt.Errorf("insert user: %w", err)
	}
	u.Email = email
	return u, nil
}

func (s *UserStore) ByEmail(ctx context.Context, email string) (domain.User, error) {
	var u domain.User
	err := s.db.QueryRowContext(ctx,
		`SELECT id, email, password_hash, created_at FROM users WHERE email = $1`,
		strings.ToLower(strings.TrimSpace(email)),
	).Scan(&u.ID, &u.Email, &u.PasswordHash, &u.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.User{}, fmt.Errorf("%w: email %q", domain.ErrNotFound, email)
	}
	if err != nil {
		return domain.User{}, fmt.Errorf("select user by email: %w", err)
	}
	return u, nil
}

func (s *UserStore) ByID(ctx context.Context, id string) (domain.User, error) {
	var u domain.User
	err := s.db.QueryRowContext(ctx,
		`SELECT id, email, password_hash, created_at FROM users WHERE id = $1`,
		id,
	).Scan(&u.ID, &u.Email, &u.PasswordHash, &u.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.User{}, fmt.Errorf("%w: user %q", domain.ErrNotFound, id)
	}
	if err != nil {
		return domain.User{}, fmt.Errorf("select user by id: %w", err)
	}
	return u, nil
}

type LocationStore struct {
	db *sql.DB
}

func NewLocationStore(db *sql.DB) *LocationStore {
	return &LocationStore{db: db}
}

func coordKey(lat, lon float64) string {
	return fmt.Sprintf("%.4f:%.4f", math.Round(lat*1e4)/1e4, math.Round(lon*1e4)/1e4)
}

func (s *LocationStore) Upsert(ctx context.Context, l domain.Location) (domain.Location, error) {
	key := coordKey(l.Latitude, l.Longitude)
	if l.CreatedAt.IsZero() {
		l.CreatedAt = time.Now().UTC()
	}
	err := s.db.QueryRowContext(ctx,
		`INSERT INTO locations (name, latitude, longitude, coord_key, country_code, timezone, created_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7)
		 ON CONFLICT (coord_key) DO UPDATE SET name = locations.name
		 RETURNING id, name, latitude, longitude, country_code, timezone, created_at`,
		l.Name, l.Latitude, l.Longitude, key, l.CountryCode, l.Timezone, l.CreatedAt,
	).Scan(&l.ID, &l.Name, &l.Latitude, &l.Longitude, &l.CountryCode, &l.Timezone, &l.CreatedAt)
	if err != nil {
		return domain.Location{}, fmt.Errorf("upsert location: %w", err)
	}
	return l, nil
}

func (s *LocationStore) ByID(ctx context.Context, id int64) (domain.Location, error) {
	var l domain.Location
	err := s.db.QueryRowContext(ctx,
		`SELECT id, name, latitude, longitude, country_code, timezone, created_at FROM locations WHERE id = $1`,
		id,
	).Scan(&l.ID, &l.Name, &l.Latitude, &l.Longitude, &l.CountryCode, &l.Timezone, &l.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Location{}, fmt.Errorf("%w: location %d", domain.ErrNotFound, id)
	}
	if err != nil {
		return domain.Location{}, fmt.Errorf("select location: %w", err)
	}
	return l, nil
}

type SavedLocationStore struct {
	db *sql.DB
}

func NewSavedLocationStore(db *sql.DB) *SavedLocationStore {
	return &SavedLocationStore{db: db}
}

func (s *SavedLocationStore) List(ctx context.Context, userID string) ([]domain.SavedLocation, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT l.id, l.name, l.latitude, l.longitude, l.country_code, l.timezone,
		        sl.alias, sl.display_order, sl.shore_normal_deg, sl.saved_at
		 FROM saved_locations sl
		 JOIN locations l ON l.id = sl.location_id
		 WHERE sl.user_id = $1
		 ORDER BY sl.display_order ASC, sl.saved_at ASC`,
		userID,
	)
	if err != nil {
		return nil, fmt.Errorf("list saved locations: %w", err)
	}
	defer rows.Close()

	var out []domain.SavedLocation
	for rows.Next() {
		var sl domain.SavedLocation
		var shoreNormal sql.NullFloat64
		if err := rows.Scan(
			&sl.LocationID, &sl.Name, &sl.Latitude, &sl.Longitude, &sl.CountryCode, &sl.Timezone,
			&sl.Alias, &sl.DisplayOrder, &shoreNormal, &sl.SavedAt,
		); err != nil {
			return nil, fmt.Errorf("scan saved location: %w", err)
		}
		if shoreNormal.Valid {
			v := shoreNormal.Float64
			sl.ShoreNormalDeg = &v
		}
		out = append(out, sl)
	}
	return out, rows.Err()
}

func (s *SavedLocationStore) Add(ctx context.Context, userID string, sl domain.SavedLocation) (domain.SavedLocation, error) {
	if sl.SavedAt.IsZero() {
		sl.SavedAt = time.Now().UTC()
	}
	var order int
	err := s.db.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(display_order) + 1, 0) FROM saved_locations WHERE user_id = $1`,
		userID,
	).Scan(&order)
	if err != nil {
		return domain.SavedLocation{}, fmt.Errorf("next display order: %w", err)
	}
	sl.DisplayOrder = order

	var shore sql.NullFloat64
	if sl.ShoreNormalDeg != nil {
		shore = sql.NullFloat64{Float64: *sl.ShoreNormalDeg, Valid: true}
	}

	_, err = s.db.ExecContext(ctx,
		`INSERT INTO saved_locations (user_id, location_id, alias, display_order, shore_normal_deg, saved_at)
		 VALUES ($1, $2, $3, $4, $5, $6)`,
		userID, sl.LocationID, sl.Alias, sl.DisplayOrder, shore, sl.SavedAt,
	)
	if err != nil {
		if isUniqueViolation(err) {
			return domain.SavedLocation{}, fmt.Errorf("%w: location %d already saved", domain.ErrConflict, sl.LocationID)
		}
		return domain.SavedLocation{}, fmt.Errorf("insert saved location: %w", err)
	}
	return sl, nil
}

func (s *SavedLocationStore) Delete(ctx context.Context, userID string, locationID int64) error {
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM saved_locations WHERE user_id = $1 AND location_id = $2`,
		userID, locationID,
	)
	if err != nil {
		return fmt.Errorf("delete saved location: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("rows affected: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("%w: location %d for user %q", domain.ErrNotFound, locationID, userID)
	}
	return nil
}

func (s *SavedLocationStore) Count(ctx context.Context, userID string) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM saved_locations WHERE user_id = $1`,
		userID,
	).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("count saved locations: %w", err)
	}
	return count, nil
}

type WindsurfProfileStore struct {
	db *sql.DB
}

func NewWindsurfProfileStore(db *sql.DB) *WindsurfProfileStore {
	return &WindsurfProfileStore{db: db}
}

func (s *WindsurfProfileStore) Save(ctx context.Context, p domain.WindsurfProfile) (domain.WindsurfProfile, error) {
	if p.UpdatedAt.IsZero() {
		p.UpdatedAt = time.Now().UTC()
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO windsurf_profiles (user_id, level, wind_speed_min, wind_speed_max, updated_at)
		 VALUES ($1, $2, $3, $4, $5)
		 ON CONFLICT (user_id) DO UPDATE SET
		     level = EXCLUDED.level,
		     wind_speed_min = EXCLUDED.wind_speed_min,
		     wind_speed_max = EXCLUDED.wind_speed_max,
		     updated_at = EXCLUDED.updated_at`,
		p.UserID, string(p.Level), p.WindSpeedMin, p.WindSpeedMax, p.UpdatedAt,
	)
	if err != nil {
		return domain.WindsurfProfile{}, fmt.Errorf("upsert windsurf profile: %w", err)
	}
	return p, nil
}

func (s *WindsurfProfileStore) ByUserID(ctx context.Context, userID string) (domain.WindsurfProfile, error) {
	var p domain.WindsurfProfile
	var level string
	err := s.db.QueryRowContext(ctx,
		`SELECT user_id, level, wind_speed_min, wind_speed_max, updated_at FROM windsurf_profiles WHERE user_id = $1`,
		userID,
	).Scan(&p.UserID, &level, &p.WindSpeedMin, &p.WindSpeedMax, &p.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.WindsurfProfile{}, fmt.Errorf("%w: windsurf profile for user %q", domain.ErrNotFound, userID)
	}
	if err != nil {
		return domain.WindsurfProfile{}, fmt.Errorf("select windsurf profile: %w", err)
	}
	p.Level = domain.SkillLevel(level)
	return p, nil
}
