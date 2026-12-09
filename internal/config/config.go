// Package config loads per-environment data source configuration.
package config

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	"gopkg.in/yaml.v3"
)

type File struct {
	// DenyCIDRs are networks the runner must never connect to (e.g. production).
	DenyCIDRs    []string                `yaml:"deny_cidrs"`
	Environments map[string]*Environment `yaml:"environments"`
}

type Environment struct {
	Vars map[string]string `yaml:"vars"`
	// GenerateAllowedVars lists env vars that LLM-generated cases may reference
	// (default: only base_url). Keep secrets out of this list unless needed.
	GenerateAllowedVars []string               `yaml:"generate_allowed_vars"`
	Datasources         map[string]*DataSource `yaml:"datasources"`

	Name      string       `yaml:"-"`
	denyCIDRs []*net.IPNet `yaml:"-"`
}

// DataSource describes one connection target. Env must equal the environment
// it is declared in; this label is the guard against copy/paste mistakes.
type DataSource struct {
	Type     string `yaml:"type"` // mysql | redis | es | http | grpc | ws | kafka | web
	Env      string `yaml:"env"`
	DSN      string `yaml:"dsn"`  // mysql
	Addr     string `yaml:"addr"` // redis/grpc host:port, es/http/ws base URL, kafka comma-separated brokers
	Username string `yaml:"username"`
	Password string `yaml:"password"`
	DB       int    `yaml:"db"`
	// AllowHosts (web): extra hosts the browser may load from (CDN, API), besides addr.
	AllowHosts []string      `yaml:"allow_hosts"`
	TLS        bool          `yaml:"tls"` // grpc / kafka
	Timeout    time.Duration `yaml:"timeout"`
}

// Load reads path, expands ${ENV_VAR} references, and selects environment env.
func Load(path, env string) (*Environment, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var f File
	if err := yaml.Unmarshal([]byte(os.ExpandEnv(string(raw))), &f); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	e, ok := f.Environments[env]
	if !ok {
		return nil, fmt.Errorf("%s: environment %q not defined", path, env)
	}
	e.Name = env
	for _, c := range f.DenyCIDRs {
		_, n, err := net.ParseCIDR(c)
		if err != nil {
			return nil, fmt.Errorf("%s: bad deny_cidrs entry %q: %w", path, c, err)
		}
		e.denyCIDRs = append(e.denyCIDRs, n)
	}
	return e, nil
}

// Datasource returns a validated data source of the wanted type.
func (e *Environment) Datasource(name, wantType string) (*DataSource, error) {
	ds, ok := e.Datasources[name]
	if !ok {
		return nil, fmt.Errorf("datasource %q not defined in environment %q", name, e.Name)
	}
	if ds.Type != wantType {
		return nil, fmt.Errorf("datasource %q is type %q, step needs %q", name, ds.Type, wantType)
	}
	if ds.Env != e.Name {
		return nil, fmt.Errorf("datasource %q is labeled env=%q but running in %q: refusing to connect", name, ds.Env, e.Name)
	}
	host, err := ds.host()
	if err != nil {
		return nil, fmt.Errorf("datasource %q: %w", name, err)
	}
	if ip := net.ParseIP(host); ip != nil {
		for _, n := range e.denyCIDRs {
			if n.Contains(ip) {
				return nil, fmt.Errorf("datasource %q: address %s is inside denied network %s", name, host, n)
			}
		}
	}
	return ds, nil
}

func (d *DataSource) host() (string, error) {
	var hostport string
	switch d.Type {
	case "mysql":
		c, err := mysql.ParseDSN(d.DSN)
		if err != nil {
			return "", fmt.Errorf("invalid dsn: %w", err)
		}
		hostport = c.Addr
	case "redis", "grpc":
		hostport = d.Addr
	case "kafka":
		hostport = strings.TrimSpace(strings.Split(d.Addr, ",")[0])
	case "es", "http", "ws", "web":
		u, err := url.Parse(d.Addr)
		if err != nil {
			return "", fmt.Errorf("invalid addr: %w", err)
		}
		hostport = u.Host
	default:
		return "", fmt.Errorf("unknown type %q", d.Type)
	}
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		return h, nil
	}
	return hostport, nil
}
