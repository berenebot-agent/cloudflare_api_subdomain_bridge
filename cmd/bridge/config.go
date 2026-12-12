package main

import (
	"errors"
	"fmt"
	"net"
	"os"
	"regexp"
	"strconv"
	"strings"
)

type Client struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Disabled    bool     `json:"disabled"`
	Key         string   `json:"key,omitempty"`
	Scope       string   `json:"scope"`
	Descendants bool     `json:"descendants"`
	Permissions []string `json:"permissions"`
}
type Config struct {
	AccountID, ZoneID, ZoneName, Token, Listen, DataDir string
	Clients                                             []Client
	AdminUsername, AdminPassword, AdminListen           string
	RatePerMin                                          int
}

var idPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,40}$`)
var labelPattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

func validHost(s string) bool {
	if len(s) < 4 || len(s) > 253 || strings.TrimSpace(s) != s || s != strings.ToLower(s) || strings.HasSuffix(s, ".") {
		return false
	}
	a := strings.Split(s, ".")
	if len(a) < 2 {
		return false
	}
	for _, l := range a {
		if !labelPattern.MatchString(l) {
			return false
		}
	}
	return true
}
func inside(host string, c Client) bool {
	return host == c.Scope || (c.Descendants && strings.HasSuffix(host, "."+c.Scope))
}
func conflicts(a, b Client) bool { return inside(a.Scope, b) || inside(b.Scope, a) }

func isPlaceholder(s string) bool {
	l := strings.ToLower(s)
	return strings.Contains(l, "replace_with") || strings.Contains(l, "changeme") || strings.Contains(l, "your_")
}
func LoadConfigFrom(environ []string) (Config, error) {
	env := map[string]string{}
	for _, v := range environ {
		parts := strings.SplitN(v, "=", 2)
		if len(parts) == 2 {
			env[parts[0]] = parts[1]
		}
	}
	c := Config{
		DataDir:       env["BRIDGE_DATA_DIR"],
		AdminUsername: env["BRIDGE_ADMIN_USERNAME"],
		AdminPassword: env["BRIDGE_ADMIN_PASSWORD"],
	}
	if strings.TrimSpace(c.AdminUsername) == "" || len(c.AdminPassword) < 12 || isPlaceholder(c.AdminUsername) || isPlaceholder(c.AdminPassword) {
		return c, errors.New("set BRIDGE_ADMIN_USERNAME and a real BRIDGE_ADMIN_PASSWORD of at least 12 bytes")
	}
	c.RatePerMin = 120
	if env["BRIDGE_RATE_PER_MIN"] != "" {
		n, e := strconv.Atoi(env["BRIDGE_RATE_PER_MIN"])
		if e != nil || n < 1 || n > 10000 {
			return c, fmt.Errorf("BRIDGE_RATE_PER_MIN must be 1..10000")
		}
		c.RatePerMin = n
	}
	host := env["BRIDGE_LISTEN_ADDR"]
	if host == "" {
		host = "0.0.0.0"
	}
	port := env["BRIDGE_PORT"]
	if port == "" {
		port = "8080"
	}
	if n, e := strconv.Atoi(port); e != nil || n < 1 || n > 65535 {
		return c, fmt.Errorf("BRIDGE_PORT must be 1..65535")
	}
	c.Listen = net.JoinHostPort(host, port)
	if c.DataDir == "" {
		c.DataDir = "/data"
	}
	if adminPort := env["BRIDGE_ADMIN_PORT"]; adminPort != "" {
		n, e := strconv.Atoi(adminPort)
		apiPort, _ := strconv.Atoi(port)
		if e != nil || n < 1 || n > 65535 || n == apiPort {
			return c, errors.New("BRIDGE_ADMIN_PORT must be a valid port different from BRIDGE_PORT")
		}
		c.AdminListen = net.JoinHostPort(host, adminPort)
	}
	return c, nil
}
func LoadConfig() (Config, error) { return LoadConfigFrom(os.Environ()) }
func hasPermission(c Client, p string) bool {
	for _, v := range c.Permissions {
		if v == p {
			return true
		}
	}
	return false
}
