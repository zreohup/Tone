package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fsnotify/fsnotify"
	"gopkg.in/yaml.v3"
)

const (
	dshReloadRetryDelay = 25 * time.Millisecond
	defaultDeepSeekURL  = "https://api.deepseek.com/anthropic"
	defaultDeepSeekKey  = "DEEPSEEK_API_KEY"
	defaultDeepSeekBase = "DEEPSEEK_BASE_URL"
)

var nonAlnumRegex = regexp.MustCompile(`[^a-zA-Z0-9]`)

type dshSnapshot struct {
	routes  []RouteMeta
	targets []routeTarget
}

// DSHSource implements Source for EDITION=onprem by watching $DSH_HOME configuration
// files in read-only mode via fsnotify and swapping route snapshots atomically.
type DSHSource struct {
	dshHome    string
	opts       sourceOptions
	client     *http.Client
	ownsClient bool
	watcher    *fsnotify.Watcher
	snap       atomic.Pointer[dshSnapshot]
	watchedMu  sync.Mutex
	watched    map[string]struct{}
	closed     atomic.Bool
	closeOnce  sync.Once
	closeErr   error
	stopCh     chan struct{}
	doneCh     chan struct{}
}

var _ Source = (*DSHSource)(nil)

// NewDSHSource creates an on-premise Source backed exclusively by $DSH_HOME files
// with zero independent Go-side model configuration variables.
func NewDSHSource(dshHome string, opts ...Option) (*DSHSource, error) {
	cfgOpts := defaultSourceOptions()
	for _, apply := range opts {
		if apply != nil {
			apply(&cfgOpts)
		}
	}

	resolvedHome, err := resolveDSHHome(dshHome, cfgOpts.envLookup)
	if err != nil {
		return nil, err
	}

	info, statErr := os.Stat(resolvedHome)
	if statErr != nil {
		return nil, fmt.Errorf("llm: stat dsh home %q: %w", resolvedHome, statErr)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("llm: dsh home %q is not a directory", resolvedHome)
	}

	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, fmt.Errorf("llm: create fsnotify watcher: %w", err)
	}

	client := cfgOpts.httpClient
	ownsClient := false
	if client == nil {
		client = &http.Client{}
		ownsClient = true
	}

	src := &DSHSource{
		dshHome:    resolvedHome,
		opts:       cfgOpts,
		client:     client,
		ownsClient: ownsClient,
		watcher:    watcher,
		watched:    make(map[string]struct{}),
		stopCh:     make(chan struct{}),
		doneCh:     make(chan struct{}),
	}

	if watchErr := src.syncWatches(); watchErr != nil {
		if closeErr := watcher.Close(); closeErr != nil {
			return nil, errors.Join(watchErr, closeErr)
		}
		return nil, watchErr
	}

	initialSnap, loadErr := src.buildSnapshot()
	if loadErr != nil {
		if closeErr := watcher.Close(); closeErr != nil {
			return nil, errors.Join(loadErr, closeErr)
		}
		return nil, loadErr
	}
	src.snap.Store(initialSnap)

	go src.watchLoop()
	return src, nil
}

func resolveDSHHome(explicit string, envLookup func(string) (string, bool)) (string, error) {
	candidate := strings.TrimSpace(explicit)
	if candidate == "" && envLookup != nil {
		if fromEnv, ok := envLookup("DSH_HOME"); ok {
			candidate = strings.TrimSpace(fromEnv)
		}
		if candidate == "" {
			if fromBotEnv, ok := envLookup("DS_BOT_HOME"); ok {
				candidate = strings.TrimSpace(fromBotEnv)
			}
		}
	}
	if candidate == "" {
		userHome, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("llm: resolve user home dir: %w", err)
		}
		dsBotDir := filepath.Join(userHome, ".ds-bot")
		if info, statErr := os.Stat(dsBotDir); statErr == nil && info.IsDir() {
			candidate = dsBotDir
		} else {
			candidate = filepath.Join(userHome, ".dsh")
		}
	}
	return filepath.Clean(candidate), nil
}

// Stream executes a real-time voice turn using the active atomic DSH route snapshot.
func (s *DSHSource) Stream(ctx context.Context, req TurnReq, onDelta func(chunk string) error) (TurnResult, error) {
	if err := ctx.Err(); err != nil {
		return TurnResult{}, err
	}
	if s.closed.Load() {
		return TurnResult{}, ErrSourceClosed
	}
	snap := s.snap.Load()
	if snap == nil || len(snap.targets) == 0 {
		return TurnResult{}, ErrNoAvailableRoute
	}
	return executeTurn(ctx, s.client, s.opts.firstTokenSLA, snap.targets, req, onDelta)
}

// Routes returns the active primary and optional backup routes from the current atomic snapshot.
func (s *DSHSource) Routes(ctx context.Context) ([]RouteMeta, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.closed.Load() {
		return nil, ErrSourceClosed
	}
	snap := s.snap.Load()
	if snap == nil || len(snap.routes) == 0 {
		return nil, ErrNoAvailableRoute
	}
	return cloneRoutes(snap.routes), nil
}

// Close stops the fsnotify watcher goroutine and releases file descriptors.
func (s *DSHSource) Close() error {
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		close(s.stopCh)
		<-s.doneCh
		s.closeErr = s.watcher.Close()
		if s.ownsClient && s.client != nil {
			s.client.CloseIdleConnections()
		}
	})
	return s.closeErr
}

func (s *DSHSource) watchLoop() {
	defer close(s.doneCh)

	var retryTimer *time.Timer
	var retryC <-chan time.Time

	stopRetry := func() {
		if retryTimer != nil {
			retryTimer.Stop()
			retryC = nil
		}
	}
	defer stopRetry()

	armRetry := func() {
		if retryTimer == nil {
			retryTimer = time.NewTimer(dshReloadRetryDelay)
		} else {
			retryTimer.Stop()
			select {
			case <-retryTimer.C:
			default:
			}
			retryTimer.Reset(dshReloadRetryDelay)
		}
		retryC = retryTimer.C
	}

	handleChange := func() {
		if syncErr := s.syncWatches(); syncErr != nil {
			armRetry()
		}
		if reloadErr := s.reloadSnapshot(); reloadErr != nil {
			armRetry()
			return
		}
		stopRetry()
	}

	for {
		select {
		case <-s.stopCh:
			return
		case event, ok := <-s.watcher.Events:
			if !ok {
				return
			}
			if event.Op == fsnotify.Chmod {
				continue
			}
			if event.Has(fsnotify.Remove) || event.Has(fsnotify.Rename) {
				s.pruneStaleWatches()
			}
			if event.Has(fsnotify.Write) || event.Has(fsnotify.Create) || event.Has(fsnotify.Rename) || event.Has(fsnotify.Remove) {
				handleChange()
			}
		case _, ok := <-s.watcher.Errors:
			if !ok {
				return
			}
		case <-retryC:
			retryC = nil
			handleChange()
		}
	}
}

func (s *DSHSource) pruneStaleWatches() {
	s.watchedMu.Lock()
	defer s.watchedMu.Unlock()

	for dir := range s.watched {
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() {
			if removeErr := s.watcher.Remove(dir); removeErr != nil {
				delete(s.watched, dir)
				continue
			}
			delete(s.watched, dir)
		}
	}
}

func (s *DSHSource) syncWatches() error {
	candidates := []string{
		s.dshHome,
		filepath.Join(s.dshHome, "bot"),
		filepath.Join(s.dshHome, "profiles"),
	}

	profilesDir := filepath.Join(s.dshHome, "profiles")
	entries, readErr := os.ReadDir(profilesDir)
	if readErr == nil {
		for _, entry := range entries {
			full := filepath.Join(profilesDir, entry.Name())
			info, statErr := os.Stat(full)
			if statErr == nil && info.IsDir() {
				candidates = append(candidates, full)
			}
		}
	} else if !errors.Is(readErr, os.ErrNotExist) {
		return fmt.Errorf("llm: read profiles dir: %w", readErr)
	}

	s.watchedMu.Lock()
	defer s.watchedMu.Unlock()

	for _, dir := range candidates {
		cleaned := filepath.Clean(dir)
		if _, exists := s.watched[cleaned]; exists {
			continue
		}
		info, err := os.Stat(cleaned)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return fmt.Errorf("llm: stat watch dir %q: %w", cleaned, err)
		}
		if !info.IsDir() {
			continue
		}
		if addErr := s.watcher.Add(cleaned); addErr != nil {
			if errors.Is(addErr, os.ErrNotExist) {
				continue
			}
			return fmt.Errorf("llm: watch dir %q: %w", cleaned, addErr)
		}
		s.watched[cleaned] = struct{}{}
	}
	return nil
}

func (s *DSHSource) reloadSnapshot() error {
	next, err := s.buildSnapshot()
	if err != nil {
		return err
	}
	prev := s.snap.Load()
	s.snap.Store(next)

	if s.opts.onReload != nil && !targetsEqual(prev, next) {
		s.opts.onReload(cloneRoutes(next.routes))
	}
	return nil
}

func targetsEqual(a, b *dshSnapshot) bool {
	if a == nil || b == nil {
		return a == b
	}
	if len(a.targets) != len(b.targets) {
		return false
	}
	for i := range a.targets {
		ta := a.targets[i]
		tb := b.targets[i]
		if ta.meta != tb.meta || ta.api != tb.api || ta.endpoint != tb.endpoint {
			return false
		}
		if len(ta.headers) != len(tb.headers) {
			return false
		}
		for k, v := range ta.headers {
			if tb.headers[k] != v {
				return false
			}
		}
	}
	return true
}

type dshCredentials struct {
	refs map[string]string
	flat map[string]string
}

func loadDSHCredentials(dshHome string) (dshCredentials, error) {
	creds := dshCredentials{
		refs: make(map[string]string),
		flat: make(map[string]string),
	}

	credPath := filepath.Join(dshHome, ".credentials.yaml")
	raw, err := os.ReadFile(credPath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return creds, fmt.Errorf("llm: read .credentials.yaml: %w", err)
		}
		altPath := filepath.Join(dshHome, ".credentials.yml")
		raw, err = os.ReadFile(altPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return creds, nil
			}
			return creds, fmt.Errorf("llm: read .credentials.yml: %w", err)
		}
	}

	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return creds, nil
	}

	var doc yaml.Node
	if unmarshalErr := yaml.Unmarshal(trimmed, &doc); unmarshalErr != nil {
		return creds, fmt.Errorf("llm: parse credentials yaml: %w", unmarshalErr)
	}
	if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return creds, nil
	}

	root := doc.Content[0]
	hasRefsBlock := false
	for i := 0; i+1 < len(root.Content); i += 2 {
		kNode := root.Content[i]
		vNode := root.Content[i+1]
		if (kNode.Value == "refs" || kNode.Value == "records") && vNode.Kind == yaml.MappingNode {
			hasRefsBlock = true
			for j := 0; j+1 < len(vNode.Content); j += 2 {
				rk := strings.TrimSpace(vNode.Content[j].Value)
				rv := vNode.Content[j+1]
				if rk != "" && rv.Kind == yaml.ScalarNode && rv.Tag != "!!null" {
					creds.refs[rk] = strings.TrimSpace(rv.Value)
				} else if rk != "" && rv.Kind == yaml.MappingNode {
					for m := 0; m+1 < len(rv.Content); m += 2 {
						mk := strings.TrimSpace(rv.Content[m].Value)
						mv := rv.Content[m+1]
						if (mk == "secret" || mk == "value" || mk == "apiKey") && mv.Kind == yaml.ScalarNode && mv.Tag != "!!null" {
							creds.refs[rk] = strings.TrimSpace(mv.Value)
							break
						}
					}
				}
			}
		}
	}

	for i := 0; i+1 < len(root.Content); i += 2 {
		k := strings.TrimSpace(root.Content[i].Value)
		v := root.Content[i+1]
		if k == "" || k == "refs" {
			continue
		}
		if k == "version" && (hasRefsBlock || v.Tag == "!!int") {
			continue
		}
		if v.Kind == yaml.ScalarNode && v.Tag != "!!null" {
			creds.flat[k] = strings.TrimSpace(v.Value)
		}
	}

	return creds, nil
}

func loadDSHDotEnv(dshHome string) (map[string]string, error) {
	out := make(map[string]string)
	envPath := filepath.Join(dshHome, ".env")
	raw, err := os.ReadFile(envPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return out, nil
		}
		return nil, fmt.Errorf("llm: read .env: %w", err)
	}

	scanner := bufio.NewScanner(bytes.NewReader(raw))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "export ") {
			line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		}
		key, val, found := strings.Cut(line, "=")
		if !found {
			continue
		}
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		out[key] = parseDotEnvValue(strings.TrimSpace(val))
	}
	if scanErr := scanner.Err(); scanErr != nil {
		return nil, fmt.Errorf("llm: scan .env: %w", scanErr)
	}
	return out, nil
}

func parseDotEnvValue(raw string) string {
	if len(raw) >= 2 && raw[0] == '\'' && raw[len(raw)-1] == '\'' {
		return raw[1 : len(raw)-1]
	}
	if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
		inner := raw[1 : len(raw)-1]
		replacer := strings.NewReplacer(`\"`, `"`, `\\`, `\`, `\n`, "\n", `\r`, "\r", `\t`, "\t")
		return replacer.Replace(inner)
	}
	if idx := strings.Index(raw, " #"); idx >= 0 {
		return strings.TrimSpace(raw[:idx])
	}
	return raw
}

func keyRefForProvider(provider string) string {
	trimmed := strings.TrimSpace(provider)
	if trimmed == "" {
		return ""
	}
	return strings.ToUpper(nonAlnumRegex.ReplaceAllString(trimmed, "_")) + "_API_KEY"
}

type dshModelSpec struct {
	ID            string `yaml:"id"`
	Name          string `yaml:"name"`
	ContextWindow int    `yaml:"contextWindow"`
	MaxTokens     int    `yaml:"maxTokens"`
}

func (m *dshModelSpec) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == yaml.ScalarNode {
		m.ID = strings.TrimSpace(value.Value)
		m.Name = m.ID
		return nil
	}
	type plainModel dshModelSpec
	var decoded plainModel
	if err := value.Decode(&decoded); err != nil {
		return err
	}
	*m = dshModelSpec(decoded)
	m.ID = strings.TrimSpace(m.ID)
	m.Name = strings.TrimSpace(m.Name)
	if m.ID == "" && m.Name != "" {
		m.ID = m.Name
	}
	return nil
}

type dshProviderSpec struct {
	DisplayName    string
	API            string
	BaseURL        string
	APIKeyEnv      string
	ExplicitKeyEnv bool
	Models         []dshModelSpec
	Disabled       bool
}

type rawPiProviderYAML struct {
	DisplayName string         `yaml:"displayName"`
	API         string         `yaml:"api"`
	BaseURL     string         `yaml:"baseURL"`
	BaseURLAlt  string         `yaml:"baseUrl"`
	APIKeyEnv   string         `yaml:"apiKeyEnv"`
	APIKeyAlt   string         `yaml:"api_key_env"`
	Models      []dshModelSpec `yaml:"models"`
}

type rawDeepSeekYAML struct {
	API        string         `yaml:"api"`
	BaseURL    string         `yaml:"baseURL"`
	BaseURLAlt string         `yaml:"baseUrl"`
	APIKeyEnv  string         `yaml:"apiKeyEnv"`
	Models     []dshModelSpec `yaml:"models"`
}

type rawAgentDefaultModelYAML struct {
	Provider string `yaml:"provider"`
	Model    string `yaml:"model"`
}

type cordisEntryYAML struct {
	ID       string    `yaml:"id"`
	Disabled bool      `yaml:"disabled"`
	Config   yaml.Node `yaml:"config"`
}

type modelSelector struct {
	provider string
	model    string
	raw      string
}

func parseModelRef(provider, model string) modelSelector {
	p := strings.TrimSpace(provider)
	m := strings.TrimSpace(model)
	if m == "" {
		return modelSelector{provider: p}
	}
	if p != "" {
		prefix := p + "/"
		if strings.HasPrefix(m, prefix) {
			m = strings.TrimSpace(strings.TrimPrefix(m, prefix))
		}
		return modelSelector{provider: p, model: m, raw: model}
	}
	if left, right, ok := strings.Cut(m, "/"); ok {
		return modelSelector{
			provider: strings.TrimSpace(left),
			model:    strings.TrimSpace(right),
			raw:      m,
		}
	}
	return modelSelector{model: m, raw: m}
}

func discoverCordisFiles(dshHome string) ([]string, error) {
	var files []string

	profilesDir := filepath.Join(dshHome, "profiles")
	entries, err := os.ReadDir(profilesDir)
	if err == nil {
		var profileNames []string
		for _, entry := range entries {
			fullDir := filepath.Join(profilesDir, entry.Name())
			info, statErr := os.Stat(fullDir)
			if statErr == nil && info.IsDir() {
				profileNames = append(profileNames, entry.Name())
			}
		}
		sort.Slice(profileNames, func(i, j int) bool {
			ri := profileOrderRank(profileNames[i])
			rj := profileOrderRank(profileNames[j])
			if ri != rj {
				return ri < rj
			}
			return profileNames[i] < profileNames[j]
		})

		for _, prof := range profileNames {
			if p := resolveCordisFileInDir(filepath.Join(profilesDir, prof)); p != "" {
				files = append(files, p)
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("llm: scan profiles dir: %w", err)
	}

	if top := resolveCordisFileInDir(dshHome); top != "" {
		files = append(files, top)
	}
	return files, nil
}

func profileOrderRank(name string) int {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "web":
		return 10
	case "desktop":
		return 20
	case "ds-bot":
		return 40
	default:
		return 30
	}
}

func resolveCordisFileInDir(dir string) string {
	primary := filepath.Join(dir, "cordis.patch.yml")
	if info, err := os.Stat(primary); err == nil && !info.IsDir() {
		return primary
	}
	alt := filepath.Join(dir, "cordis.patch.yaml")
	if info, err := os.Stat(alt); err == nil && !info.IsDir() {
		return alt
	}
	return ""
}

type dshStateFile struct {
	Prefs struct {
		DefaultBotModel dshModelField `json:"defaultBotModel"`
	} `json:"prefs"`
	MainBotIDs []string               `json:"mainBotIds"`
	Bots       map[string]dshBotEntry `json:"bots"`
}

type dshBotEntry struct {
	AppliedModel dshModelField `json:"appliedModel"`
	Model        dshModelField `json:"model"`
}

type dshModelField struct {
	sel modelSelector
}

func (f *dshModelField) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	f.sel = modelSelector{}
	if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		switch trimmed[0] {
		case '"':
			var raw string
			if err := json.Unmarshal(trimmed, &raw); err != nil {
				return err
			}
			f.sel = parseModelRef("", raw)
		case '{':
			var obj struct {
				Provider string `json:"provider"`
				Model    string `json:"model"`
			}
			if err := json.Unmarshal(trimmed, &obj); err != nil {
				return err
			}
			f.sel = parseModelRef(obj.Provider, obj.Model)
		}
	}
	return nil
}

func loadDSHBotState(dshHome string) ([]modelSelector, error) {
	statePath := filepath.Join(dshHome, "bot", "state.json")
	raw, err := os.ReadFile(statePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("llm: read bot/state.json: %w", err)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}

	var state dshStateFile
	if unmarshalErr := json.Unmarshal(trimmed, &state); unmarshalErr != nil {
		return nil, fmt.Errorf("llm: parse bot/state.json: %w", unmarshalErr)
	}

	var selectors []modelSelector
	if state.Prefs.DefaultBotModel.sel.model != "" {
		selectors = append(selectors, state.Prefs.DefaultBotModel.sel)
	}
	if len(state.MainBotIDs) > 0 && state.Bots != nil {
		mainID := strings.TrimSpace(state.MainBotIDs[0])
		if bot, ok := state.Bots[mainID]; ok {
			if bot.AppliedModel.sel.model != "" {
				selectors = append(selectors, bot.AppliedModel.sel)
			}
			if bot.Model.sel.model != "" {
				selectors = append(selectors, bot.Model.sel)
			}
		}
	}
	return selectors, nil
}

func loadDSHBotSecrets(dshHome string) map[string]string {
	out := make(map[string]string)
	secPath := filepath.Join(dshHome, "bot", "secrets.json")
	raw, err := os.ReadFile(secPath)
	if err != nil {
		return out
	}
	var parsed map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(raw), &parsed); err != nil {
		return out
	}
	for k, v := range parsed {
		if sv, ok := v.(string); ok && strings.TrimSpace(sv) != "" {
			out[strings.TrimSpace(k)] = strings.TrimSpace(sv)
		}
	}
	if nested, ok := parsed["secrets"].(map[string]any); ok {
		for k, v := range nested {
			if sv, ok := v.(string); ok && strings.TrimSpace(sv) != "" {
				out[strings.TrimSpace(k)] = strings.TrimSpace(sv)
			}
		}
	}
	return out
}

func (s *DSHSource) buildSnapshot() (*dshSnapshot, error) {
	creds, err := loadDSHCredentials(s.dshHome)
	if err != nil {
		return nil, err
	}
	dotEnv, err := loadDSHDotEnv(s.dshHome)
	if err != nil {
		return nil, err
	}

	botSecrets := loadDSHBotSecrets(s.dshHome)
	resolveSecretRef := func(val string) string {
		if strings.HasPrefix(val, "${DSH_SECRET_") && strings.HasSuffix(val, "}") {
			inner := strings.TrimSuffix(strings.TrimPrefix(val, "${DSH_SECRET_"), "}")
			if sVal := strings.TrimSpace(botSecrets[inner]); sVal != "" {
				return sVal
			}
			if sVal := strings.TrimSpace(botSecrets["DSH_SECRET_"+inner]); sVal != "" {
				return sVal
			}
		}
		return val
	}

	lookupSecret := func(ref string) string {
		key := strings.TrimSpace(ref)
		if key == "" {
			return ""
		}
		// Precedence: process env > .env > .credentials.yaml > bot/secrets.json
		if s.opts.envLookup != nil {
			if v, ok := s.opts.envLookup(key); ok {
				if tv := strings.TrimSpace(v); tv != "" {
					return resolveSecretRef(tv)
				}
			}
		}
		if v := strings.TrimSpace(dotEnv[key]); v != "" {
			return resolveSecretRef(v)
		}
		if v := strings.TrimSpace(creds.refs[key]); v != "" {
			return resolveSecretRef(v)
		}
		if v := strings.TrimSpace(creds.flat[key]); v != "" {
			return resolveSecretRef(v)
		}
		if v := strings.TrimSpace(botSecrets[key]); v != "" {
			return resolveSecretRef(v)
		}
		return ""
	}

	cordisFiles, err := discoverCordisFiles(s.dshHome)
	if err != nil {
		return nil, err
	}

	var providerOrder []string
	providers := make(map[string]*dshProviderSpec)
	var agentDefault modelSelector

	ensureProvider := func(id string) *dshProviderSpec {
		p, exists := providers[id]
		if !exists {
			p = &dshProviderSpec{}
			providers[id] = p
			providerOrder = append(providerOrder, id)
		}
		p.Disabled = false
		return p
	}

	for _, file := range cordisFiles {
		if applyErr := applyCordisPatchFile(file, lookupSecret, ensureProvider, providers, &agentDefault); applyErr != nil {
			return nil, applyErr
		}
	}

	type readyProvider struct {
		id       string
		baseURL  string
		effAPI   string
		endpoint string
		headers  map[string]string
		models   []dshModelSpec
	}

	var readyOrder []string
	readyMap := make(map[string]*readyProvider)
	var candidates []routeTarget

	for _, provID := range providerOrder {
		spec := providers[provID]
		if spec == nil || spec.Disabled {
			continue
		}
		baseURL := strings.TrimRight(strings.TrimSpace(spec.BaseURL), "/")
		if baseURL == "" {
			continue
		}
		effAPI, endpoint, epErr := resolveEndpoint(baseURL, spec.API)
		if epErr != nil {
			continue
		}

		keyRef := strings.TrimSpace(spec.APIKeyEnv)
		if keyRef == "" {
			keyRef = keyRefForProvider(provID)
		}
		secret := lookupSecret(keyRef)
		if secret == "" && !allowsKeylessInference(provID, baseURL, spec.ExplicitKeyEnv) {
			continue
		}

		headers := buildProviderHeaders(effAPI, secret)
		rp := &readyProvider{
			id:       provID,
			baseURL:  baseURL,
			effAPI:   effAPI,
			endpoint: endpoint,
			headers:  headers,
			models:   spec.Models,
		}
		readyOrder = append(readyOrder, provID)
		readyMap[provID] = rp

		seenModels := make(map[string]struct{}, len(spec.Models))
		for _, m := range spec.Models {
			mid := strings.TrimSpace(m.ID)
			if mid == "" {
				continue
			}
			if _, dup := seenModels[mid]; dup {
				continue
			}
			seenModels[mid] = struct{}{}
			candidates = append(candidates, routeTarget{
				meta: RouteMeta{
					Provider: provID,
					Model:    mid,
					BaseURL:  baseURL,
					Backup:   false,
				},
				api:      effAPI,
				endpoint: endpoint,
				headers:  cloneHeaders(headers),
			})
		}
	}

	stateSelectors, err := loadDSHBotState(s.dshHome)
	if err != nil {
		return nil, err
	}

	selectors := make([]modelSelector, 0, len(stateSelectors)+1)
	selectors = append(selectors, stateSelectors...)
	if agentDefault.model != "" {
		selectors = append(selectors, agentDefault)
	}

	findReadyProvider := func(name string) (*readyProvider, bool) {
		if rp, ok := readyMap[name]; ok {
			return rp, true
		}
		for _, id := range readyOrder {
			if strings.EqualFold(id, name) {
				return readyMap[id], true
			}
		}
		return nil, false
	}

	var primary routeTarget
	hasPrimary := false

	for _, sel := range selectors {
		if sel.model == "" && sel.raw == "" {
			continue
		}
		// Match registered providers prefix first to preserve slashes inside model IDs (e.g. Qwen/Qwen4-35B-A3B).
		if sel.raw != "" {
			for _, pid := range readyOrder {
				if strings.HasPrefix(sel.raw, pid+"/") {
					sel.provider = pid
					sel.model = strings.TrimSpace(strings.TrimPrefix(sel.raw, pid+"/"))
					break
				}
			}
		}
		if sel.provider != "" {
			if _, isRegistered := readyMap[sel.provider]; !isRegistered && sel.raw != "" {
				// If sel.provider wasn't a registered provider, check exact model match on raw string.
				for _, cand := range candidates {
					if cand.meta.Model == sel.raw {
						primary = cloneTarget(cand, false)
						hasPrimary = true
						break
					}
				}
				if hasPrimary {
					break
				}
			}
			matched := false
			for _, cand := range candidates {
				if (cand.meta.Provider == sel.provider || strings.EqualFold(cand.meta.Provider, sel.provider)) && cand.meta.Model == sel.model {
					primary = cloneTarget(cand, false)
					hasPrimary = true
					matched = true
					break
				}
			}
			if matched {
				break
			}
			if rp, ok := findReadyProvider(sel.provider); ok {
				primary = routeTarget{
					meta: RouteMeta{
						Provider: rp.id,
						Model:    sel.model,
						BaseURL:  rp.baseURL,
						Backup:   false,
					},
					api:      rp.effAPI,
					endpoint: rp.endpoint,
					headers:  cloneHeaders(rp.headers),
				}
				hasPrimary = true
				break
			}
			continue
		}

		for _, cand := range candidates {
			if cand.meta.Model == sel.model {
				primary = cloneTarget(cand, false)
				hasPrimary = true
				break
			}
		}
		if hasPrimary {
			break
		}
	}

	if !hasPrimary && len(candidates) > 0 {
		primary = cloneTarget(candidates[0], false)
		hasPrimary = true
	}

	if !hasPrimary {
		return &dshSnapshot{}, nil
	}

	targets := []routeTarget{primary}
	routes := []RouteMeta{primary.meta}

	var backup routeTarget
	hasBackup := false
	for _, cand := range candidates {
		if cand.meta.Provider != primary.meta.Provider {
			backup = cloneTarget(cand, true)
			hasBackup = true
			break
		}
	}
	if !hasBackup {
		for _, cand := range candidates {
			if cand.meta.Model != primary.meta.Model {
				backup = cloneTarget(cand, true)
				hasBackup = true
				break
			}
		}
	}

	if hasBackup {
		targets = append(targets, backup)
		routes = append(routes, backup.meta)
	}

	return &dshSnapshot{
		routes:  routes,
		targets: targets,
	}, nil
}

func applyCordisPatchFile(
	path string,
	lookupSecret func(string) string,
	ensureProvider func(string) *dshProviderSpec,
	providers map[string]*dshProviderSpec,
	agentDefault *modelSelector,
) error {
	raw, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("llm: read %q: %w", path, err)
	}
	trimmed := bytes.TrimSpace(raw)
	if err == nil && len(trimmed) > 0 {
		var entries []cordisEntryYAML
		if unmarshalErr := yaml.Unmarshal(trimmed, &entries); unmarshalErr != nil {
			return fmt.Errorf("llm: parse cordis yaml %q: %w", path, unmarshalErr)
		}

		for _, entry := range entries {
			id := strings.TrimSpace(entry.ID)
			if entry.Disabled {
				if id == "llm-deepseek" {
					if existing, ok := providers["deepseek"]; ok {
						existing.Disabled = true
					}
				}
				continue
			}

			switch id {
			case "llm-pi-ai":
				if mergeErr := mergePiAIEntry(&entry.Config, ensureProvider); mergeErr != nil {
					return fmt.Errorf("llm: decode llm-pi-ai in %q: %w", path, mergeErr)
				}

			case "llm-deepseek", "llm-deepseek-account":
				var cfg rawDeepSeekYAML
				if entry.Config.Kind == yaml.MappingNode {
					if decErr := entry.Config.Decode(&cfg); decErr != nil {
						return fmt.Errorf("llm: decode llm-deepseek in %q: %w", path, decErr)
					}
				}
				ds := ensureProvider("deepseek")
				baseURL := strings.TrimSpace(cfg.BaseURL)
				if baseURL == "" {
					baseURL = strings.TrimSpace(cfg.BaseURLAlt)
				}
				if baseURL != "" {
					ds.BaseURL = baseURL
				} else if ds.BaseURL == "" {
					if envBase := lookupSecret(defaultDeepSeekBase); envBase != "" {
						ds.BaseURL = envBase
					} else {
						ds.BaseURL = defaultDeepSeekURL
					}
				}
				if strings.TrimSpace(cfg.API) != "" {
					ds.API = strings.TrimSpace(cfg.API)
				}
				if strings.TrimSpace(cfg.APIKeyEnv) != "" {
					ds.APIKeyEnv = strings.TrimSpace(cfg.APIKeyEnv)
				} else if ds.APIKeyEnv == "" {
					ds.APIKeyEnv = defaultDeepSeekKey
				}
				ds.ExplicitKeyEnv = true
				if len(cfg.Models) > 0 {
					ds.Models = cfg.Models
				} else if len(ds.Models) == 0 {
					ds.Models = []dshModelSpec{{ID: "deepseek-chat", Name: "deepseek-chat"}}
				}

			case "agent-default-model":
				var cfg rawAgentDefaultModelYAML
				if entry.Config.Kind == yaml.MappingNode {
					if decErr := entry.Config.Decode(&cfg); decErr != nil {
						return fmt.Errorf("llm: decode agent-default-model in %q: %w", path, decErr)
					}
				}
				parsed := parseModelRef(cfg.Provider, cfg.Model)
				if parsed.model != "" {
					*agentDefault = parsed
				}
			case "agent-preset-registry":
				var reg struct {
					DefaultModel string `yaml:"defaultModel"`
					Provider     string `yaml:"provider"`
					Model        string `yaml:"model"`
				}
				if entry.Config.Kind == yaml.MappingNode {
					if decErr := entry.Config.Decode(&reg); decErr == nil {
						m := strings.TrimSpace(reg.Model)
						if m == "" {
							m = strings.TrimSpace(reg.DefaultModel)
						}
						if m != "" && agentDefault.model == "" {
							*agentDefault = parseModelRef(reg.Provider, m)
						}
					}
				}
			}
		}
	}
	return nil
}

func mergePiAIEntry(cfgNode *yaml.Node, ensureProvider func(string) *dshProviderSpec) error {
	if cfgNode != nil && cfgNode.Kind == yaml.MappingNode {
		var providersNode *yaml.Node
		for i := 0; i+1 < len(cfgNode.Content); i += 2 {
			if cfgNode.Content[i].Value == "providers" {
				providersNode = cfgNode.Content[i+1]
				break
			}
		}
		if providersNode != nil && providersNode.Kind == yaml.MappingNode {
			for i := 0; i+1 < len(providersNode.Content); i += 2 {
				provID := strings.TrimSpace(providersNode.Content[i].Value)
				valNode := providersNode.Content[i+1]
				if provID == "" || valNode.Kind != yaml.MappingNode {
					continue
				}
				var raw rawPiProviderYAML
				if err := valNode.Decode(&raw); err != nil {
					return err
				}

				dst := ensureProvider(provID)
				if strings.TrimSpace(raw.DisplayName) != "" {
					dst.DisplayName = strings.TrimSpace(raw.DisplayName)
				}
				if strings.TrimSpace(raw.API) != "" {
					dst.API = strings.TrimSpace(raw.API)
				}
				baseURL := strings.TrimSpace(raw.BaseURL)
				if baseURL == "" {
					baseURL = strings.TrimSpace(raw.BaseURLAlt)
				}
				if baseURL != "" {
					dst.BaseURL = baseURL
				}
				keyEnv := strings.TrimSpace(raw.APIKeyEnv)
				if keyEnv == "" {
					keyEnv = strings.TrimSpace(raw.APIKeyAlt)
				}
				if keyEnv != "" {
					dst.APIKeyEnv = keyEnv
					dst.ExplicitKeyEnv = true
				}
				if len(raw.Models) > 0 {
					dst.Models = raw.Models
				}
			}
		}
	}
	return nil
}

func allowsKeylessInference(providerID, baseURL string, explicitKeyEnv bool) bool {
	if explicitKeyEnv {
		return false
	}
	lowerProv := strings.ToLower(strings.TrimSpace(providerID))
	if lowerProv == "strata" || strings.HasPrefix(lowerProv, "strata-") || strings.HasPrefix(lowerProv, "strata_") {
		return true
	}
	parsed, err := url.Parse(baseURL)
	if err != nil {
		return false
	}
	host := strings.ToLower(strings.TrimSpace(parsed.Hostname()))
	if host == "" {
		return false
	}
	if host == "localhost" || strings.HasSuffix(host, ".local") || !strings.Contains(host, ".") {
		return true
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast()
}

func buildProviderHeaders(effAPI, secret string) map[string]string {
	headers := make(map[string]string, 3)
	if effAPI == apiAnthropicMessages {
		headers["anthropic-version"] = anthropicAPIVersion
		if secret != "" {
			headers["x-api-key"] = secret
			headers["Authorization"] = "Bearer " + secret
		}
		return headers
	}
	if secret != "" {
		headers["Authorization"] = "Bearer " + secret
	}
	return headers
}

func cloneHeaders(in map[string]string) map[string]string {
	var out map[string]string
	if len(in) > 0 {
		out = make(map[string]string, len(in))
		for k, v := range in {
			out[k] = v
		}
	}
	return out
}

func cloneTarget(in routeTarget, backup bool) routeTarget {
	cp := in
	cp.meta.Backup = backup
	cp.headers = cloneHeaders(in.headers)
	return cp
}
