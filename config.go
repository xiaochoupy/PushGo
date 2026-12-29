package main

import (
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

//go:embed deploy/config.example.yaml
var example string

type Config struct {
	State         string        `yaml:"state"`
	BackendHost   string        `yaml:"backend_host"`
	Runtime       string        `yaml:"runtime"`
	Listen        string        `yaml:"listen"`
	Reconcile     time.Duration `yaml:"reconcile"`
	Timeout       time.Duration `yaml:"timeout"`
	HealthTimeout time.Duration `yaml:"health_timeout"`
	Keep          int           `yaml:"keep"`
	Projects      []Project     `yaml:"projects"`
}

type ActionSource struct {
	Workflow string `yaml:"workflow"`
	Audience string `yaml:"audience"`
}

// Services are declared by the host. Repository code cannot change Docker
// privileges, mount arbitrary paths, or add extra published ports.
type Service struct {
	Name    string `yaml:"name"`
	Target  string `yaml:"target"`
	EnvFile string `yaml:"env_file"`
	Network string `yaml:"network"`
}

type Project struct {
	Actions    *ActionSource `yaml:"actions"`
	Services   []Service     `yaml:"services"`
	Name       string        `yaml:"name"`
	RepoID     int64         `yaml:"repo_id"`
	Repo       string        `yaml:"repo"`
	Branch     string        `yaml:"branch"`
	Dockerfile string        `yaml:"dockerfile"`
	TestTarget string        `yaml:"test_target"`
	EnvFile    string        `yaml:"env_file"`
	Network    string        `yaml:"network"`
	Port       int           `yaml:"port"`
	Listen     string        `yaml:"listen"`
	Health     string        `yaml:"health"`
}

var (
	projectName = regexp.MustCompile("^[a-z][a-z0-9-]{0,30}$")
	gitBranch   = regexp.MustCompile("^[A-Za-z0-9_][A-Za-z0-9_./-]*$")
	githubRepo  = regexp.MustCompile(`^(https://github\.com/|git@github\.com:)[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	revision    = regexp.MustCompile("^[0-9a-f]{40}$")
	deliveryID  = regexp.MustCompile("^[A-Za-z0-9_-]{1,100}$")
)

func readConfig(path string) (Config, error) {
	c := Config{
		State: "/var/lib/pushgo", Runtime: "/run/pushgo", Listen: "127.0.0.1:9191",
		Reconcile: 5 * time.Minute, Timeout: 15 * time.Minute, HealthTimeout: time.Minute, Keep: 3,
	}
	f, err := os.Open(path)
	if err != nil {
		return c, err
	}
	defer f.Close()
	dec := yaml.NewDecoder(f)
	dec.KnownFields(true)
	if err = dec.Decode(&c); err != nil {
		return c, err
	}
	return c, c.validate()
}

func localAddress(addr string) bool {
	host, raw, e := net.SplitHostPort(addr)
	port, err := strconv.Atoi(raw)
	return e == nil && err == nil && host == "127.0.0.1" && port > 0 && port <= 65535 && strconv.Itoa(port) == raw
}

func dedicatedPath(path string) bool {
	return filepath.IsAbs(path) && path != "/" && filepath.Clean(path) == path && !strings.ContainsAny(path, "?#")
}

func (c *Config) validate() error {
	overlap := strings.HasPrefix(c.State+"/", c.Runtime+"/") || strings.HasPrefix(c.Runtime+"/", c.State+"/")
	if !dedicatedPath(c.State) || !dedicatedPath(c.Runtime) || overlap || !localAddress(c.Listen) {
		return errors.New("state/runtime must be separate absolute paths; listen must use 127.0.0.1")
	}
	if c.BackendHost != "" && c.BackendHost != "127.0.0.1" && c.BackendHost != "host.docker.internal" {
		return errors.New("backend_host must be 127.0.0.1 or host.docker.internal")
	}
	if len(c.Projects) == 0 || c.Keep < 2 || c.Timeout < time.Second || c.HealthTimeout < time.Second || c.Reconcile < 0 || (c.Reconcile > 0 && c.Reconcile < time.Minute) {
		return errors.New("check projects, timeout, health_timeout, reconcile (0 or >=1m), keep (>=2)")
	}
	seen := map[string]bool{c.Listen: true}
	for i := range c.Projects {
		p := &c.Projects[i]
		if p.Branch == "" {
			p.Branch = "master"
		}
		if p.Dockerfile == "" {
			p.Dockerfile = "Dockerfile"
		}
		if p.Health == "" {
			p.Health = "/health"
		}
		if !projectName.MatchString(p.Name) || seen[p.Name] || p.RepoID <= 0 || !githubRepo.MatchString(p.Repo) || strings.Contains(p.Repo, "..") {
			return fmt.Errorf("project %d: check unique name, repo_id and GitHub URL", i+1)
		}
		badBranch := !gitBranch.MatchString(p.Branch) || strings.Contains(p.Branch, "..") ||
			strings.Contains(p.Branch, "//") || strings.HasSuffix(p.Branch, "/")
		badFile := !filepath.IsLocal(p.Dockerfile) || !gitBranch.MatchString(p.Dockerfile) || strings.Contains(p.Dockerfile, "..")
		if badBranch || badFile || (p.TestTarget != "" && !deliveryID.MatchString(p.TestTarget)) {
			return fmt.Errorf("%s: invalid Git branch, Dockerfile or test target", p.Name)
		}
		u, err := url.ParseRequestURI(p.Health)
		if p.Port < 1 || p.Port > 65535 || seen[p.Listen] || !localAddress(p.Listen) || err != nil || u.IsAbs() || !strings.HasPrefix(p.Health, "/") || strings.HasPrefix(p.Health, "//") {
			return fmt.Errorf("%s: check port, unique loopback listener and health path", p.Name)
		}
		if p.Network != "" && (!projectName.MatchString(p.Network) || p.Network == "host" || p.Network == "none" || p.Network == "bridge" || p.Network == "default") {
			return fmt.Errorf("%s: invalid external application network", p.Name)
		}
		if p.EnvFile != "" && (!filepath.IsAbs(p.EnvFile) || strings.ContainsAny(p.EnvFile, "$\r\n")) {
			return fmt.Errorf("%s: invalid runtime env_file", p.Name)
		}
		if a := p.Actions; a != nil {
			u, err := url.Parse(a.Audience)
			if err != nil || u.Scheme != "https" || u.Host == "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil ||
				!regexp.MustCompile(`^[A-Za-z0-9_-]+\.ya?ml$`).MatchString(a.Workflow) {
				return fmt.Errorf("%s: specify an HTTPS audience and GitHub Actions workflow filename", p.Name)
			}
		}
		used := map[string]bool{"app": true}
		for _, svc := range p.Services {
			if !projectName.MatchString(svc.Name) || used[svc.Name] || !deliveryID.MatchString(svc.Target) ||
				(svc.EnvFile != "" && (!dedicatedPath(svc.EnvFile) || strings.ContainsAny(svc.EnvFile, "$\r\n"))) ||
				(svc.Network != "" && (!projectName.MatchString(svc.Network) || svc.Network == "bridge" || svc.Network == "host" || svc.Network == "none" || svc.Network == "default")) {
				return fmt.Errorf("%s: invalid service %s", p.Name, svc.Name)
			}
			used[svc.Name] = true
		}
		seen[p.Name] = true
		seen[p.Listen] = true
	}
	return nil
}

func (c Config) project(name string) (Project, bool) {
	for _, p := range c.Projects {
		if p.Name == name {
			return p, true
		}
	}
	return Project{}, false
}
func (c Config) control() string { return filepath.Join(c.State, "control.sock") }

func (c Config) hooks() string            { return filepath.Join(c.Runtime, "hooks.sock") }
func (c Config) route(name string) string { return filepath.Join(c.Runtime, name+".json") }

func (c Config) release(id int64) string { return filepath.Join(c.State, "releases", fmt.Sprint(id)) }
func atomicFile(path string, data []byte, mode os.FileMode) error {
	f, e := os.CreateTemp(filepath.Dir(path), ".write-*")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	if _, e = f.Write(data); e == nil {
		e = f.Chmod(mode)
	}
	if e == nil {
		e = f.Sync()
	}
	if closeErr := f.Close(); e == nil {
		e = closeErr
	}
	if e != nil {
		return e
	}
	return os.Rename(f.Name(), path)
}

func newKey() string {
	var data [32]byte
	rand.Read(data[:])
	return hex.EncodeToString(data[:])
}
