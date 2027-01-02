package mysql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	native "github.com/go-sql-driver/mysql"
	"github.com/gradii/framework/contracts/database"
	"github.com/gradii/framework/errors"
	mysqlerrors "github.com/gradii/mysql/errors"
)

// NewConnector validates an endpoint without opening a connection. Explicit
// connectors and DSNs retain their native options, including TLS/session settings.
func NewConnector(endpoint database.Config) (driver.Connector, error) {
	if endpoint.Connector != nil {
		return endpoint.Connector, nil
	}
	config, err := connectorConfig(endpoint)
	if err != nil {
		return nil, err
	}
	var zone string
	if endpoint.Dsn == "" {
		zone = config.Loc.String()
		if config.Loc == time.UTC {
			zone = "+00:00"
		}
		config.Params = map[string]string{"time_zone": "'" + zone + "'"}
	}
	connector, err := native.NewConnector(config)
	if err != nil {
		return nil, err
	}
	return &sessionConnector{Connector: connector, timezone: zone}, nil
}

type sessionConnector struct {
	driver.Connector
	timezone string
	resolved atomic.Pointer[string]
}

// Timezone is the zone used to interpret text returned by this pool.
func (c *sessionConnector) Timezone() string {
	if zone := c.resolved.Load(); zone != nil {
		return *zone
	}
	return c.timezone
}

func (c *sessionConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	if c.resolved.Load() == nil {
		zone, err := sessionTimezone(ctx, conn.(driver.QueryerContext))
		if err != nil {
			_ = conn.Close()
			return nil, err
		}
		c.resolved.Store(&zone)
	}
	return conn, nil
}

func sessionTimezone(ctx context.Context, conn driver.QueryerContext) (string, error) {
	rows, err := conn.QueryContext(ctx, "SELECT @@session.time_zone, TIMESTAMPDIFF(SECOND, UTC_TIMESTAMP(), NOW())", nil)
	if err != nil {
		return "", err
	}
	values := make([]driver.Value, 2)
	var zone sql.NullString
	if err = rows.Next(values); err == nil {
		err = zone.Scan(values[0])
	}
	if err == nil && zone.String == "SYSTEM" {
		// The server's system timezone can differ from the application host's.
		var offset sql.NullInt64
		err = offset.Scan(values[1])
		zone.String = formatSecondsOffset(offset.Int64)
	}
	if closeErr := rows.Close(); err == nil {
		err = closeErr
	}
	return zone.String, err
}

func formatSecondsOffset(seconds int64) string {
	sign := "+"
	if seconds < 0 {
		sign = "-"
		seconds = -seconds
	}
	return fmt.Sprintf("%s%02d:%02d", sign, seconds/3600, (seconds%3600)/60)
}

func connectorConfig(endpoint database.Config) (*native.Config, error) {
	if endpoint.Dsn != "" {
		return native.ParseDSN(endpoint.Dsn)
	}
	if endpoint.Host == "" {
		return nil, errors.DatabaseConfigNotFound
	}
	port := endpoint.Port
	if port == 0 {
		port = 3306
	}
	if port < 1 || port > 65535 {
		return nil, mysqlerrors.InvalidPort.Args(port)
	}
	loc, err := mysqlLocation(endpoint.Timezone)
	if err != nil {
		return nil, err
	}

	config := native.NewConfig()
	config.Net = "tcp"
	config.Addr = net.JoinHostPort(strings.Trim(endpoint.Host, "[]"), strconv.Itoa(port))
	config.User, config.Passwd, config.DBName = endpoint.Username, endpoint.Password, endpoint.Database
	config.ParseTime, config.MultiStatements = true, true
	if endpoint.Charset != "" {
		if err := config.Apply(native.Charset(endpoint.Charset, "")); err != nil {
			return nil, err
		}
		// Parse the driver's own encoding to preserve its charset fallback-list
		// semantics while keeping credential values as supplied by the application.
		parsed, err := native.ParseDSN(config.FormatDSN())
		if err != nil {
			return nil, err
		}
		parsed.User, parsed.Passwd, parsed.DBName = config.User, config.Passwd, config.DBName
		config = parsed
	}
	// A fixed offset is a valid MySQL time_zone but cannot be parsed as an
	// IANA location by ParseDSN, so set Loc after the charset round trip.
	config.Loc = loc
	return config, nil
}

func mysqlLocation(name string) (*time.Location, error) {
	if name == "" || strings.EqualFold(name, "UTC") {
		return time.UTC, nil
	}
	if name[0] != '+' && name[0] != '-' {
		if strings.EqualFold(name, "Local") {
			return nil, mysqlerrors.InvalidTimezone.Args(name)
		}
		loc, err := time.LoadLocation(name)
		if err != nil {
			return nil, err
		}
		if strings.ContainsAny(loc.String(), "'\\") {
			return nil, mysqlerrors.InvalidTimezone.Args(name)
		}
		return loc, nil
	}
	parsed, err := time.Parse("-07:00", name)
	if err != nil {
		return nil, err
	}
	_, offset := parsed.Zone()
	if offset <= -14*3600 || offset > 14*3600 || parsed.Format("-07:00") != name {
		return nil, mysqlerrors.InvalidTimezone.Args(name)
	}
	return time.FixedZone(name, offset), nil
}
