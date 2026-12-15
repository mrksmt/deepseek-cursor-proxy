package config

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/spf13/viper"

	"github.com/mrksmt/deepseek-cursor-proxy/internal/models"
)

const (
	AppDirName               = ".deepseek-cursor-proxy"
	ConfigFileName           = "config.yaml"
	ReasoningContentFileName = "reasoning_content.sqlite3"

	defaultHost                     = "127.0.0.1"
	defaultPort                     = 9000
	defaultUpstreamBaseURL          = "https://api.deepseek.com"
	defaultUpstreamModel            = "deepseek-flash"
	defaultThinking                 = "enabled"
	defaultReasoningEffort          = "medium"
	defaultDisplayReasoning         = true
	defaultCollapsibleReasoning     = true
	defaultNgrok                    = true
	defaultVerbose                  = false
	defaultRequestTimeout           = 300.0
	defaultMaxRequestBodyBytes      = 20 * 1024 * 1024
	defaultCORS                     = false
	defaultMissingReasoningStrategy = "recover"
	defaultReasoningCacheMaxAge     = 30 * 24 * 60 * 60
	defaultReasoningCacheMaxRows    = 100000
	defaultMaxConcurrentRequests    = 10
	defaultOTelServiceName          = "deepseek-cursor-proxy-go"
	// Truncation defaults. Zero disables the corresponding limit.
	// max_messages is the primary guard: Cursor's own window (200k-300k)
	// fills up from accumulated history long before DeepSeek's 1M does, so
	// trimming by message count is what actually prevents Cursor's silent
	// self-summarization. max_prompt_tokens is a coarse secondary guard.
	defaultMaxMessages     = 200
	defaultMaxPromptTokens = 0
	// Retries on upstream 429/5xx or connection errors, before any byte
	// reaches the client.
	defaultUpstreamMaxRetries = 2
)

// Config holds all configuration for the proxy.
type Config struct {
	Host                        string  `mapstructure:"host"`
	Port                        int     `mapstructure:"port"`
	UpstreamBaseURL             string  `mapstructure:"base_url"`
	UpstreamModel               string  `mapstructure:"model"`
	Thinking                    string  `mapstructure:"thinking"`
	ReasoningEffort             string  `mapstructure:"reasoning_effort"`
	RequestTimeout              float64 `mapstructure:"request_timeout"`
	MaxRequestBodyBytes         int64   `mapstructure:"max_request_body_bytes"`
	ReasoningContentPath        string  `mapstructure:"reasoning_content_path"`
	MissingReasoningStrategy    string  `mapstructure:"missing_reasoning_strategy"`
	ReasoningCacheMaxAgeSeconds int     `mapstructure:"reasoning_cache_max_age_seconds"`
	ReasoningCacheMaxRows       int     `mapstructure:"reasoning_cache_max_rows"`
	DisplayReasoning            bool    `mapstructure:"display_reasoning"`
	CollapsibleReasoning        bool    `mapstructure:"collapsible_reasoning"`
	CORS                        bool    `mapstructure:"cors"`
	Verbose                     bool    `mapstructure:"verbose"`
	Ngrok                       bool    `mapstructure:"ngrok"`
	NgrokURL                    string  `mapstructure:"ngrok_url"`
	MaxConcurrentRequests       int     `mapstructure:"max_concurrent_requests"`
	MaxMessages                 int     `mapstructure:"max_messages"`
	MaxPromptTokens             int     `mapstructure:"max_prompt_tokens"`
	UpstreamMaxRetries          int     `mapstructure:"upstream_max_retries"`
	OTelEndpoint                string  `mapstructure:"otel_endpoint"`
	OTelServiceName             string  `mapstructure:"otel_service_name"`
	ClearReasoningCache         bool    `mapstructure:"-"`
}

// defaultAppDir returns ~/.deepseek-cursor-proxy.
func defaultAppDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("cannot determine home directory: %w", err)
	}
	return filepath.Join(home, AppDirName), nil
}

// defaultConfigPath returns the default config file path.
func defaultConfigPath() (string, error) {
	dir, err := defaultAppDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, ConfigFileName), nil
}

// defaultReasoningContentPath returns the default SQLite path.
func defaultReasoningContentPath() (string, error) {
	dir, err := defaultAppDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, ReasoningContentFileName), nil
}

// NewDefaultConfig creates a Config with all defaults applied.
func NewDefaultConfig() *Config {
	return &Config{
		Host:                        defaultHost,
		Port:                        defaultPort,
		UpstreamBaseURL:             defaultUpstreamBaseURL,
		UpstreamModel:               defaultUpstreamModel,
		Thinking:                    defaultThinking,
		ReasoningEffort:             defaultReasoningEffort,
		RequestTimeout:              defaultRequestTimeout,
		MaxRequestBodyBytes:         defaultMaxRequestBodyBytes,
		MissingReasoningStrategy:    defaultMissingReasoningStrategy,
		ReasoningCacheMaxAgeSeconds: defaultReasoningCacheMaxAge,
		ReasoningCacheMaxRows:       defaultReasoningCacheMaxRows,
		DisplayReasoning:            defaultDisplayReasoning,
		CollapsibleReasoning:        defaultCollapsibleReasoning,
		CORS:                        defaultCORS,
		Verbose:                     defaultVerbose,
		Ngrok:                       defaultNgrok,
		MaxConcurrentRequests:       defaultMaxConcurrentRequests,
		MaxMessages:                 defaultMaxMessages,
		MaxPromptTokens:             defaultMaxPromptTokens,
		UpstreamMaxRetries:          defaultUpstreamMaxRetries,
	}
}

// defaultConfigYAML returns the default YAML config content.
func defaultConfigYAML() string {
	return fmt.Sprintf(`# This file was created automatically at ~/.deepseek-cursor-proxy/config.yaml.
# API keys are read from Cursor's Authorization header and forwarded upstream.

# `+"`model`"+` is the fallback when a request has no model; Cursor's requested
# DeepSeek model name is otherwise respected.
base_url: %s
model: %s
thinking: %s
reasoning_effort: %s
display_reasoning: %t
collapsible_reasoning: %t

host: %s
port: %d
ngrok: %t
verbose: %t
request_timeout: %.0f
max_request_body_bytes: %d
cors: %t

reasoning_content_path: %s
missing_reasoning_strategy: %s
reasoning_cache_max_age_seconds: %d
reasoning_cache_max_rows: %d
max_concurrent_requests: %d

# History truncation. Zero disables the respective limit.
# max_messages trims the oldest conversation rounds once the message count
# exceeds it (system messages and the latest user turn are always kept).
# It is a soft cap: history is cut on round boundaries, so the kept count
# may land below the cap rather than exactly on it. Default: %d.
# It can be overridden per request via a named model name suffix, e.g.
# "deepseek-flash:low:nothink:mm200" or "deepseek-flash:mm300". Suffix order
# does not matter.
# max_prompt_tokens is a coarse secondary guard on estimated prompt size.
max_messages: %d
max_prompt_tokens: %d

# Retries on DeepSeek 429/5xx or connection errors, before any byte reaches
# Cursor. request_timeout bounds the wait for response headers and the
# silence between stream chunks, not the total response time.
upstream_max_retries: %d
`,
		defaultUpstreamBaseURL,
		defaultUpstreamModel,
		defaultThinking,
		defaultReasoningEffort,
		defaultDisplayReasoning,
		defaultCollapsibleReasoning,
		defaultHost,
		defaultPort,
		defaultNgrok,
		defaultVerbose,
		defaultRequestTimeout,
		defaultMaxRequestBodyBytes,
		defaultCORS,
		ReasoningContentFileName,
		defaultMissingReasoningStrategy,
		defaultReasoningCacheMaxAge,
		defaultReasoningCacheMaxRows,
		defaultMaxConcurrentRequests,
		defaultMaxMessages,
		defaultMaxMessages,
		defaultMaxPromptTokens,
		defaultUpstreamMaxRetries,
	)
}

// ensureDefaultConfig creates the default config file if it does not exist.
func ensureDefaultConfig(configPath string) error {
	if _, err := os.Stat(configPath); err == nil {
		return nil // exists
	} else if !os.IsNotExist(err) {
		return err
	}
	dir := filepath.Dir(configPath)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("cannot create config directory %s: %w", dir, err)
	}
	if err := os.WriteFile(configPath, []byte(defaultConfigYAML()), 0600); err != nil {
		return fmt.Errorf("cannot write default config %s: %w", configPath, err)
	}
	return nil
}

// resolveReasoningContentPath resolves the reasoning content path.
// If relative, it resolves relative to the config directory.
func resolveReasoningContentPath(path string, configDir string) (string, error) {
	if path == "" {
		return defaultReasoningContentPath()
	}
	if filepath.IsAbs(path) {
		return path, nil
	}
	return filepath.Abs(filepath.Join(configDir, path))
}

// BuildRootCommand builds the cobra root command with all flags and viper binding.
func BuildRootCommand() (*cobra.Command, *Config, error) {
	cfg := NewDefaultConfig()

	rootCmd := &cobra.Command{
		Use:   "deepseek-cursor-proxy",
		Short: "OpenAI-compatible HTTP proxy for DeepSeek API",
		Long: `A local proxy that sits between Cursor and the DeepSeek API,
solving compatibility issues with DeepSeek's thinking-mode tool-call API.`,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return nil // actual run is in main
		},
	}

	// Config path flag
	defaultCfgPath, err := defaultConfigPath()
	if err != nil {
		return nil, nil, fmt.Errorf("cannot determine default config path: %w", err)
	}
	rootCmd.Flags().String("config", defaultCfgPath, "Path to YAML config file")

	// Bind CLI flags (viper compatible naming)
	rootCmd.Flags().String("host", defaultHost, "Bind host")
	rootCmd.Flags().Int("port", defaultPort, "Bind port")
	rootCmd.Flags().String("base-url", defaultUpstreamBaseURL, "DeepSeek base URL")
	rootCmd.Flags().String("model", defaultUpstreamModel, "Fallback DeepSeek model")
	rootCmd.Flags().String("thinking", defaultThinking, "Thinking mode: enabled or disabled")
	rootCmd.Flags().String("reasoning-effort", defaultReasoningEffort, "Reasoning effort: "+strings.Join(models.SupportedReasoningEfforts, ", "))
	rootCmd.Flags().Float64("request-timeout", defaultRequestTimeout, "Upstream timeout in seconds: wait for response headers and max silence between stream chunks")
	rootCmd.Flags().Int64("max-request-body-bytes", defaultMaxRequestBodyBytes, "Maximum accepted request body size")
	rootCmd.Flags().String("missing-reasoning-strategy", defaultMissingReasoningStrategy, "Strategy: recover or reject")
	rootCmd.Flags().Int("reasoning-cache-max-age-seconds", defaultReasoningCacheMaxAge, "Maximum cache row age in seconds")
	rootCmd.Flags().Int("reasoning-cache-max-rows", defaultReasoningCacheMaxRows, "Maximum cache rows")
	rootCmd.Flags().Int("max-messages", defaultMaxMessages, "Trim oldest conversation rounds above this message count (0 disables)")
	rootCmd.Flags().Int("max-prompt-tokens", defaultMaxPromptTokens, "Coarse estimated-prompt-token ceiling (0 disables)")
	rootCmd.Flags().Bool("display-reasoning", defaultDisplayReasoning, "Mirror reasoning_content into visible content")
	rootCmd.Flags().Bool("collapsible-reasoning", defaultCollapsibleReasoning, "Use Markdown details for mirrored reasoning")
	rootCmd.Flags().Bool("cors", defaultCORS, "Send permissive CORS headers")
	rootCmd.Flags().Bool("verbose", defaultVerbose, "Log detailed request information")
	rootCmd.Flags().Bool("ngrok", defaultNgrok, "Start an ngrok tunnel")
	rootCmd.Flags().String("ngrok-url", "", "Reserved ngrok endpoint / custom domain")
	rootCmd.Flags().String("otel-endpoint", "", "OpenTelemetry OTLP gRPC endpoint (e.g. host.docker.internal:4317)")
	rootCmd.Flags().String("otel-service-name", defaultOTelServiceName, "OpenTelemetry service name")
	rootCmd.Flags().Int("max-concurrent-requests", defaultMaxConcurrentRequests, "Maximum concurrent requests (extra requests get 429)")
	rootCmd.Flags().Int("upstream-max-retries", defaultUpstreamMaxRetries, "Retries on upstream 429/5xx or connection errors before responding")
	rootCmd.Flags().Bool("clear-reasoning-cache", false, "Clear the reasoning cache and exit")

	// Bind pflags to viper
	if err := viper.BindPFlags(rootCmd.Flags()); err != nil {
		return nil, nil, fmt.Errorf("cannot bind flags: %w", err)
	}

	// Environment variable mapping
	viper.SetEnvPrefix("DEEPSEEK")
	viper.SetEnvKeyReplacer(strings.NewReplacer("-", "_"))
	viper.AutomaticEnv()

	return rootCmd, cfg, nil
}

// LoadConfig loads configuration from file and CLI flags.
// configPath is the path to the YAML config file; if empty, uses default.
func LoadConfig(rootCmd *cobra.Command, cfg *Config) error {
	configPath, _ := rootCmd.Flags().GetString("config")

	// Record the flag set so changed-flag detection can find these flags.
	RegisterFlagSet(rootCmd.Flags())

	// Ensure default config file exists
	if configPath != "" {
		if err := ensureDefaultConfig(configPath); err != nil {
			return fmt.Errorf("cannot ensure config file: %w", err)
		}
	}

	// Set viper config file
	if configPath != "" {
		viper.SetConfigFile(configPath)
		if err := viper.ReadInConfig(); err != nil {
			// It's okay if the file doesn't exist yet for custom paths
			if _, ok := err.(viper.ConfigFileNotFoundError); !ok {
				return fmt.Errorf("cannot read config file: %w", err)
			}
		}
	}

	// Read every value through Viper's Get* rather than Unmarshal.
	//
	// Unmarshal does not honor Viper's precedence chain: it builds the result
	// from the merged config map, where values read from the YAML file sit on
	// top of values bound from CLI flags. The practical effect was that a value
	// in config.yaml silently overrode the same flag passed on the command line.
	//
	// Viper treats "max-messages" (the pflag name) and "max_messages" (the YAML
	// key) as two distinct keys, so GetString("host") alone would only ever see
	// the flag side. getKey resolves a flag-style key against its YAML
	// underscore equivalent and returns whichever the user actually set.
	cfg.Host = getStringKey("host")
	cfg.Port = getIntKey("port")
	cfg.UpstreamBaseURL = getStringKey("base-url")
	cfg.UpstreamModel = getStringKey("model")
	cfg.Thinking = getStringKey("thinking")
	cfg.ReasoningEffort = getStringKey("reasoning-effort")
	cfg.RequestTimeout = getFloat64Key("request-timeout")
	cfg.MaxRequestBodyBytes = getInt64Key("max-request-body-bytes")
	cfg.ReasoningContentPath = getStringKey("reasoning-content-path")
	cfg.MissingReasoningStrategy = getStringKey("missing-reasoning-strategy")
	cfg.ReasoningCacheMaxAgeSeconds = getIntKey("reasoning-cache-max-age-seconds")
	cfg.ReasoningCacheMaxRows = getIntKey("reasoning-cache-max-rows")
	cfg.DisplayReasoning = getBoolKey("display-reasoning")
	cfg.CollapsibleReasoning = getBoolKey("collapsible-reasoning")
	cfg.CORS = getBoolKey("cors")
	cfg.Verbose = getBoolKey("verbose")
	cfg.Ngrok = getBoolKey("ngrok")
	cfg.NgrokURL = getStringKey("ngrok-url")
	cfg.MaxConcurrentRequests = getIntKey("max-concurrent-requests")
	cfg.MaxMessages = getIntKey("max-messages")
	cfg.MaxPromptTokens = getIntKey("max-prompt-tokens")
	cfg.UpstreamMaxRetries = getIntKey("upstream-max-retries")

	// OTel flags are bound to Viper like the rest; their empty flag defaults
	// let a config-file or env value take effect when no flag is given.
	cfg.OTelEndpoint = getStringKey("otel-endpoint")
	cfg.OTelServiceName = getStringKey("otel-service-name")

	// Normalize values
	cfg.Thinking = normalizeString(cfg.Thinking, defaultThinking)
	if cfg.Thinking != "enabled" && cfg.Thinking != "disabled" {
		cfg.Thinking = defaultThinking
	}

	cfg.MissingReasoningStrategy = normalizeString(cfg.MissingReasoningStrategy, defaultMissingReasoningStrategy)
	if cfg.MissingReasoningStrategy != "recover" && cfg.MissingReasoningStrategy != "reject" {
		cfg.MissingReasoningStrategy = defaultMissingReasoningStrategy
	}

	// Resolve reasoning content path
	configDir := filepath.Dir(configPath)
	resolvedPath, err := resolveReasoningContentPath(cfg.ReasoningContentPath, configDir)
	if err != nil {
		return fmt.Errorf("cannot resolve reasoning content path: %w", err)
	}
	cfg.ReasoningContentPath = resolvedPath

	// Strip trailing slash from base URL
	cfg.UpstreamBaseURL = strings.TrimRight(cfg.UpstreamBaseURL, "/")

	// Check clear-reasoning-cache flag
	cfg.ClearReasoningCache, _ = rootCmd.Flags().GetBool("clear-reasoning-cache")

	return nil
}

// Viper keeps a flag-style key ("max-messages") and its YAML spelling
// ("max_messages") as two separate entries; neither overwrites the other.
// These helpers resolve a value against both, preferring whichever the user
// actually provided, so precedence ends up as:
//
//	CLI flag > env var > config file (either spelling) > flag default
//
// A CLI flag is detected via pflag's Changed, because its bound default is
// always present and would otherwise mask the file.
func getStringKey(key string) string {
	if v, ok := changedOrSetString(key); ok {
		return v
	}
	return viper.GetString(key)
}

func getIntKey(key string) int {
	if v, ok := changedOrSetInt(key); ok {
		return v
	}
	return viper.GetInt(key)
}

func getInt64Key(key string) int64 {
	if v, ok := changedOrSetInt64(key); ok {
		return v
	}
	return viper.GetInt64(key)
}

func getFloat64Key(key string) float64 {
	if v, ok := changedOrSetFloat64(key); ok {
		return v
	}
	return viper.GetFloat64(key)
}

func getBoolKey(key string) bool {
	if v, ok := changedOrSetBool(key); ok {
		return v
	}
	return viper.GetBool(key)
}

// yamlKey converts a flag-style key to its YAML spelling.
func yamlKey(key string) string { return strings.ReplaceAll(key, "-", "_") }

func changedOrSetString(key string) (string, bool) {
	if f := lookupFlag(key); f != nil && f.Changed {
		return viper.GetString(key), true
	}
	if viper.InConfig(yamlKey(key)) {
		return viper.GetString(yamlKey(key)), true
	}
	if v := os.Getenv(envName(key)); v != "" {
		return v, true
	}
	return "", false
}

func changedOrSetInt(key string) (int, bool) {
	if f := lookupFlag(key); f != nil && f.Changed {
		return viper.GetInt(key), true
	}
	if viper.InConfig(yamlKey(key)) {
		return viper.GetInt(yamlKey(key)), true
	}
	if v := os.Getenv(envName(key)); v != "" {
		return viper.GetInt(key), true
	}
	return 0, false
}

func changedOrSetInt64(key string) (int64, bool) {
	if f := lookupFlag(key); f != nil && f.Changed {
		return viper.GetInt64(key), true
	}
	if viper.InConfig(yamlKey(key)) {
		return viper.GetInt64(yamlKey(key)), true
	}
	if v := os.Getenv(envName(key)); v != "" {
		return viper.GetInt64(key), true
	}
	return 0, false
}

func changedOrSetFloat64(key string) (float64, bool) {
	if f := lookupFlag(key); f != nil && f.Changed {
		return viper.GetFloat64(key), true
	}
	if viper.InConfig(yamlKey(key)) {
		return viper.GetFloat64(yamlKey(key)), true
	}
	if v := os.Getenv(envName(key)); v != "" {
		return viper.GetFloat64(key), true
	}
	return 0, false
}

func changedOrSetBool(key string) (bool, bool) {
	if f := lookupFlag(key); f != nil && f.Changed {
		return viper.GetBool(key), true
	}
	if viper.InConfig(yamlKey(key)) {
		return viper.GetBool(yamlKey(key)), true
	}
	if v := os.Getenv(envName(key)); v != "" {
		return viper.GetBool(key), true
	}
	return false, false
}

// lookupFlag returns the bound pflag for a Viper key, or nil when the key has
// no flag. BindPFlags stores the flag set privately, so the command that owns
// the flags is recorded once at wiring time and consulted here.
func lookupFlag(key string) *pflag.Flag {
	for _, fs := range flagSets {
		if f := fs.Lookup(key); f != nil {
			return f
		}
	}
	return nil
}

// flagSets holds every pflag set bound to Viper. BindPFlags is called from
// BuildRootCommand; registering the set here keeps changed-flag detection
// working for flags that never enter the process-wide pflag.CommandLine.
var flagSets []*pflag.FlagSet

// RegisterFlagSet records a flag set for later changed-flag lookups. It
// replaces any previously recorded set, so repeated LoadConfig calls across
// tests do not see stale flags.
func RegisterFlagSet(fs *pflag.FlagSet) {
	flagSets = nil
	if fs == nil {
		return
	}
	flagSets = append(flagSets, fs)
}

// envName maps a flag-style key to its DEEPSEEK_* environment variable.
func envName(key string) string {
	return "DEEPSEEK_" + strings.ToUpper(strings.ReplaceAll(key, "-", "_"))
}

func normalizeString(val, defaultVal string) string {
	val = strings.TrimSpace(strings.ToLower(val))
	if val == "" {
		return defaultVal
	}
	return val
}

// Validate checks the configuration for validity.
func (c *Config) Validate() error {
	if c.Port < 1 || c.Port > 65535 {
		return fmt.Errorf("port must be between 1 and 65535, got %d", c.Port)
	}
	if c.MaxRequestBodyBytes < 1024 {
		return fmt.Errorf("max_request_body_bytes must be at least 1024")
	}
	if c.RequestTimeout <= 0 {
		return fmt.Errorf("request_timeout must be positive")
	}
	if c.MaxConcurrentRequests < 1 {
		return fmt.Errorf("max_concurrent_requests must be at least 1")
	}
	if c.MaxMessages < 0 {
		return fmt.Errorf("max_messages must be >= 0, got %d", c.MaxMessages)
	}
	if c.UpstreamMaxRetries < 0 {
		return fmt.Errorf("upstream_max_retries must be >= 0, got %d", c.UpstreamMaxRetries)
	}
	if c.MaxPromptTokens < 0 {
		return fmt.Errorf("max_prompt_tokens must be >= 0, got %d", c.MaxPromptTokens)
	}
	if !slices.Contains(models.SupportedReasoningEfforts, strings.ToLower(strings.TrimSpace(c.ReasoningEffort))) {
		return fmt.Errorf("reasoning_effort must be one of %s, got %q",
			strings.Join(models.SupportedReasoningEfforts, ", "), c.ReasoningEffort)
	}
	return nil
}
