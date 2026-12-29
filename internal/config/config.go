package config

import (
	"fmt"
	"os"
	"strconv"

	"gopkg.in/yaml.v3"
)

// NodeBootstrap describes how a node should be bootstrapped.
type NodeBootstrap struct {
	Mode       string `yaml:"mode"`
	SourceNode string `yaml:"sourceNode"`
}

// DefaultPort is the port PostgreSQL listens on when a node sets none.
const DefaultPort = 5432

// Node represents a pgEdge Spock node from the Helm config.
type Node struct {
	Name     string `yaml:"name"`
	Hostname string `yaml:"hostname"`
	// Port is the port PostgreSQL listens on at Hostname. Zero means
	// DefaultPort. InternalHostname always uses DefaultPort: it names the
	// CloudNativePG service, which listens there.
	Port             int           `yaml:"port"`
	InternalHostname string        `yaml:"internalHostname"`
	Bootstrap        NodeBootstrap `yaml:"bootstrap"`
}

// Config holds all configuration for the init-spock job.
type Config struct {
	AppName    string
	DBName     string
	Namespace  string
	AdminUser  string
	PgEdgeUser string
	ResetSpock bool
	// VerifyServerCerts is false only when the chart sets
	// VERIFY_SERVER_CERTS=false.
	VerifyServerCerts bool
	Nodes             []Node
}

// LoadNodes reads node definitions from a YAML file.
func LoadNodes(path string) ([]Node, error) {
	data, err := os.ReadFile(path) //nolint:gosec // G304: path is the operator-supplied config file
	if err != nil {
		return nil, fmt.Errorf("read nodes config: %w", err)
	}
	var nodes []Node
	if err := yaml.Unmarshal(data, &nodes); err != nil {
		return nil, fmt.Errorf("parse nodes config: %w", err)
	}
	for _, n := range nodes {
		if n.Port < 0 || n.Port > 65535 {
			return nil, fmt.Errorf("node %s: port %d is not between 1 and 65535", n.Name, n.Port)
		}
	}
	return nodes, nil
}

// HostnamePort returns the port PostgreSQL listens on at Hostname.
func (n Node) HostnamePort() int {
	if n.Port == 0 {
		return DefaultPort
	}
	return n.Port
}

// Load reads the full job configuration from env vars and the node YAML file.
func Load(nodesPath string) (*Config, error) {
	appName := os.Getenv("APP_NAME")
	if appName == "" {
		return nil, fmt.Errorf("APP_NAME environment variable is required")
	}
	dbName := os.Getenv("DB_NAME")
	if dbName == "" {
		return nil, fmt.Errorf("DB_NAME environment variable is required")
	}
	namespace := os.Getenv("NAMESPACE")
	if namespace == "" {
		namespace = "default"
	}
	adminUser := os.Getenv("ADMIN_USER")
	if adminUser == "" {
		adminUser = "admin"
	}
	resetSpock, _ := strconv.ParseBool(os.Getenv("RESET_SPOCK"))
	verify, err := strconv.ParseBool(os.Getenv("VERIFY_SERVER_CERTS"))
	if err != nil {
		verify = true
	}
	nodes, err := LoadNodes(nodesPath)
	if err != nil {
		return nil, err
	}
	return &Config{
		AppName:           appName,
		DBName:            dbName,
		Namespace:         namespace,
		AdminUser:         adminUser,
		PgEdgeUser:        "pgedge",
		ResetSpock:        resetSpock,
		VerifyServerCerts: verify,
		Nodes:             nodes,
	}, nil
}
