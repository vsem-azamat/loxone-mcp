// Package assist lets phone assistants control the home over HTTPS: it is the fulfillment and
// the OAuth server of a private Google Home cloud-to-cloud integration, and a small command API
// for Siri Shortcuts. People sign in with Google and must be on the configured list. Every change
// goes through the write path of package server, with the same safety rules and audit record as
// an agent's.
package assist

import (
	"bytes"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Config is the assistants' configuration file.
type Config struct {
	Listen    string       `yaml:"listen"`     // host:port, behind a TLS proxy
	PublicURL string       `yaml:"public_url"` // https://<host>
	SignIn    SignInConfig `yaml:"sign_in"`
	// GoogleHome is absent when only the Siri API is used.
	GoogleHome *GoogleHomeConfig `yaml:"google_home"`
}

// SignInConfig is the Google OAuth client people sign in with, and who may.
type SignInConfig struct {
	ClientID         string   `yaml:"client_id"`
	ClientSecretFile string   `yaml:"client_secret_file"`
	Emails           []string `yaml:"emails"`

	clientSecret string
}

// GoogleHomeConfig is the cloud-to-cloud integration. The client id and secret are the ones this
// server issues to Google, entered in the Google Home Developer Console.
type GoogleHomeConfig struct {
	ProjectID        string `yaml:"project_id"`
	ClientID         string `yaml:"client_id"`
	ClientSecretFile string `yaml:"client_secret_file"`

	clientSecret string
}

var projectID = regexp.MustCompile(`^[a-z][a-z0-9-]{4,29}$`)

// LoadConfig reads the configuration file and the secret files it names. A relative secret path
// is relative to the configuration file.
func LoadConfig(path string) (*Config, error) {
	b, err := os.ReadFile(path) //nolint:gosec // the path is configuration
	if err != nil {
		return nil, fmt.Errorf("assistants: %w", err)
	}
	var c Config
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("assistants: %w", err)
	}
	secret := func(name, file string) (string, error) {
		if file == "" {
			return "", fmt.Errorf("%s is required", name)
		}
		if !filepath.IsAbs(file) {
			file = filepath.Join(filepath.Dir(path), file)
		}
		b, err := os.ReadFile(file) //nolint:gosec // the path is configuration
		if err != nil {
			return "", fmt.Errorf("%s: %w", name, err)
		}
		s := strings.TrimSpace(string(b))
		if s == "" {
			return "", fmt.Errorf("%s: the file is empty", name)
		}
		return s, nil
	}
	var errs []error
	c.SignIn.clientSecret, err = secret("sign_in.client_secret_file", c.SignIn.ClientSecretFile)
	errs = append(errs, err)
	if g := c.GoogleHome; g != nil {
		g.clientSecret, err = secret("google_home.client_secret_file", g.ClientSecretFile)
		errs = append(errs, err)
	}
	errs = append(errs, c.validate())
	if err := errors.Join(errs...); err != nil {
		return nil, fmt.Errorf("assistants: %w", err)
	}
	return &c, nil
}

func (c *Config) validate() error {
	var errs []error
	if c.Listen == "" {
		errs = append(errs, errors.New("listen is required"))
	}
	u, err := url.Parse(c.PublicURL)
	if err != nil || u.Scheme != "https" || u.Host == "" || strings.Trim(u.Path, "/") != "" || u.RawQuery != "" {
		errs = append(errs, errors.New("public_url must be https://<host>"))
	}
	c.PublicURL = strings.TrimRight(c.PublicURL, "/")
	if c.SignIn.ClientID == "" {
		errs = append(errs, errors.New("sign_in.client_id is required"))
	}
	if len(c.SignIn.Emails) == 0 {
		errs = append(errs, errors.New("sign_in.emails is empty: nobody could sign in"))
	}
	for i, e := range c.SignIn.Emails {
		c.SignIn.Emails[i] = strings.ToLower(strings.TrimSpace(e))
		if name, domain, ok := strings.Cut(c.SignIn.Emails[i], "@"); !ok || name == "" || domain == "" {
			errs = append(errs, fmt.Errorf("sign_in.emails: entry %d is not an email address", i+1))
		}
	}
	if g := c.GoogleHome; g != nil {
		if !projectID.MatchString(g.ProjectID) {
			errs = append(errs, errors.New("google_home.project_id is not a Google project id"))
		}
		if g.ClientID == "" {
			errs = append(errs, errors.New("google_home.client_id is required"))
		}
	}
	return errors.Join(errs...)
}

func (c *Config) allowed(email string) bool {
	for _, e := range c.SignIn.Emails {
		if e == email {
			return true
		}
	}
	return false
}
