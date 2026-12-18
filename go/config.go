package parallelworks

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"time"
)

const (
	pwDirectoryName     = "pw"
	credentialsFileName = ".credentials"
	xdgCredentialsName  = "credentials"
)

// Sentinel errors for config and context operations
var (
	ErrNoContextConfigured  = errors.New("no context configured; use 'pw auth' to authenticate")
	ErrNoCredentials        = errors.New("you must first authenticate using \"pw auth\"")
	ErrContextNotFound      = errors.New("context not found")
	ErrContextAlreadyExists = errors.New("context already exists")
	ErrCannotDeleteCurrent  = errors.New("cannot delete current context without --force")
	ErrNoContextsAvailable  = errors.New("no contexts available")
	ErrEmptyContextName     = errors.New("context name cannot be empty")
	ErrMultipleContexts     = errors.New("multiple contexts exist for this user/server combination; use --context-name to specify which to update or to create a new one")
	// ErrContextIsWorkload is a credential that would replace a workload `pw agent enroll` registered, whose
	// registration and key `pw agent disconnect` must remove first.
	ErrContextIsWorkload = errors.New("that context is an enrolled workload; disconnect it first with pw agent disconnect")
	// ErrSudoWouldLockOut is a save run as root through sudo that would leave a root-owned credentials file in another user's directory.
	ErrSudoWouldLockOut = errors.New("refusing to write the credentials file as root into another user's directory: a root-owned file would lock them out of pw; run it without sudo")
)

// Identity represents a saved authentication context in the credentials file.
// Fields of the file it doesn't model are kept and written back unchanged.
type Identity struct {
	ApiKey        string `json:"apikey,omitempty"`
	Token         string `json:"token,omitempty"`
	Server        string `json:"server"`
	Name          string `json:"name"`
	CanonicalName string `json:"canonicalName,omitempty"` // user:<username>@<server>
	Organization  string `json:"organization"`
	// OAuth is the state of a `pw auth login` sign-in, kept opaque here so
	// rewriting the file through this type does not drop it.
	OAuth json.RawMessage `json:"oauth,omitempty"`
	// Workload is the state of a workload `pw agent enroll` registered, which
	// signs in with its own key; kept opaque for the same reason.
	Workload json.RawMessage `json:"workload,omitempty"`

	extra map[string]json.RawMessage
}

func (id Identity) MarshalJSON() ([]byte, error) {
	type plain Identity
	return marshalWithUnknown(plain(id), id.extra)
}

func (id *Identity) UnmarshalJSON(data []byte) error {
	type plain Identity
	return unmarshalWithUnknown(data, (*plain)(id), &id.extra)
}

// renewedByCLI reports a context whose access token the pw CLI renews.
func (id *Identity) renewedByCLI() bool {
	return id.ApiKey == "" && (len(id.OAuth) > 0 || len(id.Workload) > 0)
}

// Credential returns the API key or JWT token from this identity.
func (id *Identity) Credential() string {
	if id.ApiKey != "" {
		return id.ApiKey
	}
	return id.Token
}

// Username extracts the username from CanonicalName (format: "user:<username>@<server>"),
// or for an enrolled workload, from the subject it acts for.
func (id *Identity) Username() string {
	if len(id.Workload) > 0 {
		var workload struct {
			Subject string `json:"subject"`
		}
		if json.Unmarshal(id.Workload, &workload) == nil && workload.Subject != "" {
			return strings.TrimPrefix(workload.Subject, "user:")
		}
	}
	if id.CanonicalName == "" {
		return ""
	}
	atIdx := strings.Index(id.CanonicalName, "@")
	if atIdx == -1 {
		return ""
	}
	subject := id.CanonicalName[:atIdx]
	// Remove "user:" prefix if present
	return strings.TrimPrefix(subject, "user:")
}

// CredentialConfig represents the PW credentials file at ~/.config/pw/credentials.
// Fields of the file it doesn't model, such as the pw CLI's cached bucket
// credentials, are kept and written back unchanged.
type CredentialConfig struct {
	Identities      map[string]Identity `json:"identities"`
	CurrentIdentity string              `json:"currentIdentity"`

	// path is the file path this config was loaded from (not serialized)
	path  string `json:"-"`
	extra map[string]json.RawMessage
}

func (c CredentialConfig) MarshalJSON() ([]byte, error) {
	type plain CredentialConfig
	return marshalWithUnknown(plain(c), c.extra)
}

func (c *CredentialConfig) UnmarshalJSON(data []byte) error {
	type plain CredentialConfig
	return unmarshalWithUnknown(data, (*plain)(c), &c.extra)
}

// unmarshalWithUnknown decodes data into known, a struct, and the members none of its fields take into extra.
func unmarshalWithUnknown(data []byte, known any, extra *map[string]json.RawMessage) error {
	if err := json.Unmarshal(data, known); err != nil {
		return err
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(data, &members); err != nil {
		return err
	}
	fields := reflect.TypeOf(known).Elem()
	for i := range fields.NumField() {
		field := fields.Field(i)
		if !field.IsExported() {
			continue
		}
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if name == "" {
			name = field.Name
		}
		for member := range members {
			// encoding/json matches a member to a field case-insensitively.
			if strings.EqualFold(member, name) {
				delete(members, member)
			}
		}
	}
	*extra = nil
	if len(members) > 0 {
		*extra = members
	}
	return nil
}

// marshalWithUnknown encodes known, then extra's members in name order.
func marshalWithUnknown(known any, extra map[string]json.RawMessage) ([]byte, error) {
	data, err := json.Marshal(known)
	if err != nil || len(extra) == 0 {
		return data, err
	}
	names := make([]string, 0, len(extra))
	for name := range extra {
		names = append(names, name)
	}
	sort.Strings(names)
	out := bytes.NewBuffer(data[:len(data)-1])
	for _, name := range names {
		if out.Len() > 1 {
			out.WriteByte(',')
		}
		key, err := json.Marshal(name)
		if err != nil {
			return nil, err
		}
		out.Write(key)
		out.WriteByte(':')
		out.Write(extra[name])
	}
	out.WriteByte('}')
	return out.Bytes(), nil
}

// ContextInfo represents information about a context for display.
type ContextInfo struct {
	Name         string `json:"name"`
	Server       string `json:"server"`
	Organization string `json:"organization"`
	IsCurrent    bool   `json:"isCurrent"`
}

// DefaultCredentialConfigPath returns the credentials file path,
// ~/.config/pw/credentials (PW_CREDENTIALS_DIR overrides). It must resolve
// identically to the CLI's internal/paths.CredentialsFile (guarded by an
// equivalence test); XDG is computed here rather than via os.UserConfigDir so
// macOS matches Linux.
func DefaultCredentialConfigPath() (string, error) {
	if override := os.Getenv("PW_CREDENTIALS_DIR"); override != "" {
		return filepath.Join(override, credentialsFileName), nil
	}
	base, err := xdgHome("XDG_CONFIG_HOME", ".config")
	if err != nil {
		return "", err
	}
	return filepath.Join(base, pwDirectoryName, xdgCredentialsName), nil
}

func xdgHome(envVar, inHome string) (string, error) {
	if v := os.Getenv(envVar); filepath.IsAbs(v) {
		return v, nil
	}
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("unable to get home directory: %w", err)
	}
	return filepath.Join(homeDir, inHome), nil
}

// LoadCredentialConfig reads the credentials file from DefaultCredentialConfigPath.
func LoadCredentialConfig() (*CredentialConfig, error) {
	path, err := DefaultCredentialConfigPath()
	if err != nil {
		return nil, err
	}
	return LoadCredentialConfigFrom(path)
}

// LoadCredentialConfigFrom reads the credentials file from a specific path.
func LoadCredentialConfigFrom(path string) (*CredentialConfig, error) {
	cfg, _, err := readCredentialConfig(path)
	return cfg, err
}

// readCredentialConfig also reports whether the file held a config, rather than being missing, empty or unparseable.
func readCredentialConfig(path string) (*CredentialConfig, bool, error) {
	cfg := &CredentialConfig{path: path}

	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		// No file — return empty config
		cfg.Identities = make(map[string]Identity)
		return cfg, false, nil
	}
	if err != nil {
		return nil, false, err
	}

	// Treat empty, whitespace-only, or unparseable files the same as a missing
	// file. A partial write from a crashed `pw auth ...` (pre-atomic-write) can
	// leave the file in an invalid state; rather than forcing the caller to
	// delete it manually, return an empty config so the next save overwrites it
	// via the atomic write path.
	if len(bytes.TrimSpace(data)) == 0 {
		cfg.Identities = make(map[string]Identity)
		return cfg, false, nil
	}

	if err := json.Unmarshal(data, cfg); err != nil {
		fmt.Fprintf(os.Stderr, "warning: credentials file (%s) is unparseable, treating as missing; re-authenticate with 'pw auth' to recover\n", path)
		cfg = &CredentialConfig{path: path, Identities: make(map[string]Identity)}
		return cfg, false, nil
	}
	if cfg.Identities == nil {
		cfg.Identities = make(map[string]Identity)
	}
	return cfg, true, nil
}

// Save writes the config back to its original path, as SaveTo does.
func (c *CredentialConfig) Save() error {
	if c.path == "" {
		path, err := DefaultCredentialConfigPath()
		if err != nil {
			return err
		}
		c.path = path
	}
	return c.SaveTo(c.path)
}

// SaveTo writes the config's contexts and current context to path while
// holding the lock the pw CLI takes to write the file. Fields CredentialConfig
// doesn't model are kept as the file has them now. The contexts are written as
// they are in c, so a context pw changed since c was loaded, such as a sign-in
// it renewed, is put back; UpdateCredentialConfig changes the file without that race.
func (c *CredentialConfig) SaveTo(path string) error {
	return updateCredentialFile(context.Background(), path, func(latest *CredentialConfig, read bool) error {
		latest.Identities, latest.CurrentIdentity = c.Identities, c.CurrentIdentity
		if !read {
			latest.extra = c.extra
		}
		return nil
	})
}

// writeCredentialFile replaces path with a 0600 file holding cfg, keeping the owner of the file it replaces. confirm
// runs right before the rename, and an error from it leaves the file as it was.
func writeCredentialFile(path string, cfg *CredentialConfig, confirm func() error) error {
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}

	dirPath, name := filepath.Dir(path), filepath.Base(path)
	// One handle on the directory from the owner check to the rename, so swapping it or a parent mid-write can't land the kept owner's file elsewhere.
	dir, openErr := os.OpenRoot(dirPath)
	var uid, gid int
	var keepOwner bool
	if openErr == nil {
		defer dir.Close()
		uid, gid, keepOwner = replacementOwner(os.Geteuid(), dir, name)
	}
	// A file a write under sudo left owned by root would lock its user out of pw.
	if !keepOwner && sudoWouldLockOut(os.Geteuid(), os.Getenv("SUDO_USER"), dirPath) {
		return ErrSudoWouldLockOut
	}
	if openErr != nil {
		if err := os.MkdirAll(dirPath, 0700); err != nil {
			return err
		}
		if dir, err = os.OpenRoot(dirPath); err != nil {
			return err
		}
		defer dir.Close()
	}

	// Write atomically: write to a temp file in the same dir, fsync, then rename.
	// A crash mid-write would otherwise leave the credentials file truncated or
	// partially written, which fails json.Unmarshal on the next read.
	tmpName := name + ".tmp." + rand.Text()
	tmp, err := dir.OpenFile(tmpName, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Remove(tmpName) }()

	if err := tmp.Chmod(0600); err != nil {
		tmp.Close()
		return err
	}
	if keepOwner {
		if err := tmp.Chown(uid, gid); err != nil {
			tmp.Close()
			return err
		}
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := confirm(); err != nil {
		return err
	}
	return dir.Rename(tmpName, name)
}

// resolveOptions holds options for identity resolution.
type resolveOptions struct {
	context      string
	platformHost string
	cliCommand   string
	cliTimeout   time.Duration
}

// ResolveOption configures identity resolution.
type ResolveOption func(*resolveOptions)

// WithContext overrides the context name (equivalent to --context flag).
func WithContext(name string) ResolveOption {
	return func(o *resolveOptions) {
		o.context = name
	}
}

// WithPlatformHost overrides the platform host (equivalent to --platform-host flag).
func WithPlatformHost(host string) ResolveOption {
	return func(o *resolveOptions) {
		o.platformHost = host
	}
}

// WithCLICommand sets the pw executable that renews a `pw auth` sign-in
// (default DefaultCLICommand, looked up on PATH).
func WithCLICommand(command string) ResolveOption {
	return func(o *resolveOptions) {
		o.cliCommand = command
	}
}

// WithCLITimeout bounds each run of the pw CLI that renews a `pw auth`
// sign-in (default DefaultCLITimeout).
func WithCLITimeout(timeout time.Duration) ResolveOption {
	return func(o *resolveOptions) {
		o.cliTimeout = timeout
	}
}

// ResolveIdentity returns the active identity using this priority:
//  1. PW_API_KEY env var → construct identity from credential
//  2. context option (from WithContext / --context flag)
//  3. PW_CONTEXT env var
//  4. CredentialConfig.CurrentIdentity
func (c *CredentialConfig) ResolveIdentity(opts ...ResolveOption) (*Identity, error) {
	var o resolveOptions
	for _, opt := range opts {
		opt(&o)
	}
	_, identity, err := c.resolve(o)
	return identity, err
}

// resolve also names the context the identity came from, empty for PW_API_KEY.
func (c *CredentialConfig) resolve(o resolveOptions) (string, *Identity, error) {
	if credential := os.Getenv("PW_API_KEY"); credential != "" {
		identity, err := c.identityFromCredential(credential, o)
		return "", identity, err
	}

	contextName := c.selectedContext(o.context)
	if contextName == "" {
		return "", nil, ErrNoContextConfigured
	}

	identity, exists := c.Identities[contextName]
	if !exists {
		return "", nil, fmt.Errorf("context %q not found", contextName)
	}

	if o.platformHost != "" {
		identity.Server = o.platformHost
	}

	return contextName, &identity, nil
}

// selectedContext is the context the CLI uses too: the override, then
// PW_CONTEXT, then the current context.
func (c *CredentialConfig) selectedContext(override string) string {
	if override != "" {
		return override
	}
	if envCtx := os.Getenv("PW_CONTEXT"); envCtx != "" {
		return envCtx
	}
	return c.CurrentIdentity
}

// identityFromCredential constructs an identity from a raw credential string.
// A token that names no platform, such as an access token `pw auth token
// --print` printed, is sent to PW_PLATFORM_HOST, else the selected context's server.
func (c *CredentialConfig) identityFromCredential(credential string, o resolveOptions) (*Identity, error) {
	host := o.platformHost
	if host == "" {
		extracted, err := ExtractPlatformHost(credential)
		switch {
		case err == nil:
			host = extracted
		case errors.Is(err, ErrNoPlatformHost):
			if host, err = unnamedCredentialHost(c, o.context); err != nil {
				return nil, err
			}
		default:
			return nil, err
		}
	}

	id := &Identity{
		Server: host,
	}
	if IsToken(credential) {
		id.Token = credential
	} else {
		id.ApiKey = credential
	}
	return id, nil
}

// unnamedCredentialHost is PW_PLATFORM_HOST, else the selected context's server; cfg nil loads the file only if needed.
func unnamedCredentialHost(cfg *CredentialConfig, context string) (string, error) {
	if host := os.Getenv("PW_PLATFORM_HOST"); host != "" {
		return host, nil
	}
	if cfg == nil {
		loaded, err := LoadCredentialConfig()
		if err != nil {
			return "", err
		}
		cfg = loaded
	}
	if host := cfg.Identities[cfg.selectedContext(context)].Server; host != "" {
		return host, nil
	}
	return "", ErrNoPlatformHost
}

// Contexts returns a sorted list of all contexts.
func (c *CredentialConfig) Contexts() []ContextInfo {
	if len(c.Identities) == 0 {
		return nil
	}

	contexts := make([]ContextInfo, 0, len(c.Identities))
	for name, identity := range c.Identities {
		contexts = append(contexts, ContextInfo{
			Name:         name,
			Server:       identity.Server,
			Organization: identity.Organization,
			IsCurrent:    name == c.CurrentIdentity,
		})
	}

	sort.Slice(contexts, func(i, j int) bool {
		return contexts[i].Name < contexts[j].Name
	})

	return contexts
}

// ContextNames returns just the context names, sorted (useful for tab completion).
func (c *CredentialConfig) ContextNames() []string {
	contexts := c.Contexts()
	names := make([]string, len(contexts))
	for i, ctx := range contexts {
		names[i] = ctx.Name
	}
	return names
}

// SetCurrentContext switches the active context.
func (c *CredentialConfig) SetCurrentContext(name string) error {
	if name == "" {
		return ErrEmptyContextName
	}
	if _, exists := c.Identities[name]; !exists {
		return ErrContextNotFound
	}
	c.CurrentIdentity = name
	return nil
}

// RenameContext renames a context from oldName to newName.
func (c *CredentialConfig) RenameContext(oldName, newName string) error {
	if oldName == "" || newName == "" {
		return ErrEmptyContextName
	}

	identity, exists := c.Identities[oldName]
	if !exists {
		return ErrContextNotFound
	}
	if _, exists := c.Identities[newName]; exists {
		return ErrContextAlreadyExists
	}

	// Set canonical name if empty (handles legacy contexts)
	if identity.CanonicalName == "" {
		identity.CanonicalName = oldName
	}
	identity.Name = newName

	c.Identities[newName] = identity
	delete(c.Identities, oldName)

	if c.CurrentIdentity == oldName {
		c.CurrentIdentity = newName
	}
	return nil
}

// DeleteContext removes a context by name.
// If force is false and it's the current context, returns ErrCannotDeleteCurrent.
// Returns the new current context name (empty if none remain or deleted wasn't current).
func (c *CredentialConfig) DeleteContext(name string, force bool) (newCurrent string, err error) {
	if name == "" {
		return "", ErrEmptyContextName
	}
	if _, exists := c.Identities[name]; !exists {
		return "", ErrContextNotFound
	}
	if c.CurrentIdentity == name && !force {
		return "", ErrCannotDeleteCurrent
	}

	wasCurrent := c.CurrentIdentity == name
	delete(c.Identities, name)

	if wasCurrent {
		c.CurrentIdentity = ""
		if len(c.Identities) > 0 {
			names := make([]string, 0, len(c.Identities))
			for n := range c.Identities {
				names = append(names, n)
			}
			sort.Strings(names)
			c.CurrentIdentity = names[0]
			newCurrent = c.CurrentIdentity
		}
	}
	return newCurrent, nil
}

// UpsertContext creates or updates a context.
// If contextName is empty, uses canonicalName matching to find the right context.
// To save it, call it through UpdateCredentialConfig:
//
//	err := parallelworks.UpdateCredentialConfig(ctx, func(cfg *parallelworks.CredentialConfig) error {
//		return cfg.UpsertContext("", canonicalName, server, org, credential)
//	})
func (c *CredentialConfig) UpsertContext(contextName, canonicalName, server, org, credential string) error {
	if c.Identities == nil {
		c.Identities = make(map[string]Identity)
	}

	var apiKey, token string
	if IsAPIKey(credential) {
		apiKey = credential
	} else {
		token = credential
	}

	if contextName != "" {
		if existing, exists := c.Identities[contextName]; exists {
			if len(existing.Workload) > 0 {
				return ErrContextIsWorkload
			}
			existing.ApiKey = apiKey
			existing.Token = token
			existing.OAuth = nil
			existing.Server = server
			existing.Organization = org
			existing.Name = contextName
			if existing.CanonicalName == "" {
				existing.CanonicalName = canonicalName
			}
			c.Identities[contextName] = existing
		} else {
			c.Identities[contextName] = Identity{
				ApiKey:        apiKey,
				Token:         token,
				Server:        server,
				Name:          contextName,
				CanonicalName: canonicalName,
				Organization:  org,
			}
		}
		c.CurrentIdentity = contextName
		return nil
	}

	// No explicit name — use canonical name matching
	count := c.countContextsByCanonicalName(canonicalName)
	if count > 1 {
		return ErrMultipleContexts
	}

	existingName := c.findContextByCanonicalName(canonicalName)
	if existingName != "" {
		existing := c.Identities[existingName]
		if len(existing.Workload) > 0 {
			return ErrContextIsWorkload
		}
		existing.ApiKey = apiKey
		existing.Token = token
		existing.OAuth = nil
		existing.Server = server
		existing.Organization = org
		c.Identities[existingName] = existing
		c.CurrentIdentity = existingName
	} else {
		c.Identities[canonicalName] = Identity{
			ApiKey:        apiKey,
			Token:         token,
			Server:        server,
			Name:          canonicalName,
			CanonicalName: canonicalName,
			Organization:  org,
		}
		c.CurrentIdentity = canonicalName
	}
	return nil
}

func (c *CredentialConfig) findContextByCanonicalName(canonicalName string) string {
	for name, identity := range c.Identities {
		if identity.CanonicalName == canonicalName {
			return name
		}
	}
	return ""
}

func (c *CredentialConfig) countContextsByCanonicalName(canonicalName string) int {
	count := 0
	for _, identity := range c.Identities {
		if identity.CanonicalName == canonicalName {
			count++
		}
	}
	return count
}

// NewClientFromCredentialConfig creates an authenticated client from the credentials file.
// Respects PW_API_KEY, PW_CONTEXT env vars, and flag overrides via ResolveOption.
// A context signed in with `pw auth`, or enrolled with `pw agent enroll`, is
// renewed through the pw CLI (see CLIAuth).
//
// ResolveOption values (WithContext, WithPlatformHost) are extracted from opts
// and used for identity resolution. Remaining ClientOption values configure the client.
func NewClientFromCredentialConfig(opts ...any) (*Client, error) {
	var resolveOpts []ResolveOption
	var clientOpts []ClientOption

	for _, opt := range opts {
		switch v := opt.(type) {
		case ResolveOption:
			resolveOpts = append(resolveOpts, v)
		case ClientOption:
			clientOpts = append(clientOpts, v)
		}
	}

	var o resolveOptions
	for _, opt := range resolveOpts {
		opt(&o)
	}

	cfg, err := LoadCredentialConfig()
	if err != nil {
		return nil, err
	}

	contextName, identity, err := cfg.resolve(o)
	if err != nil {
		return nil, err
	}

	credential := identity.Credential()
	var auth AuthProvider
	switch {
	case identity.renewedByCLI():
		auth = &CLIAuth{Command: o.cliCommand, Context: contextName, Timeout: o.cliTimeout}
	case credential == "":
		return nil, ErrNoCredentials
	case IsToken(credential):
		auth = &BearerAuth{Token: credential}
	default:
		auth = &BasicAuth{Username: credential, Password: ""}
	}

	// Use identity.Server as base URL (respects platform host overrides)
	host := identity.Server
	if !strings.HasPrefix(host, "http://") && !strings.HasPrefix(host, "https://") {
		host = "https://" + host
	}

	return NewClient(host, append([]ClientOption{WithAuth(auth)}, clientOpts...)...), nil
}

// Auth returns the provider that authenticates the client's requests, nil when it sends no credential.
func (c *Client) Auth() AuthProvider {
	return c.auth
}

// PlatformHost returns the hostname from the client's base URL (without protocol prefix).
func (c *Client) PlatformHost() string {
	host := c.baseURL
	host = strings.TrimPrefix(host, "https://")
	host = strings.TrimPrefix(host, "http://")
	return host
}
