package app

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
	"github.com/pfisterer/cloud-self-service-golib/envconf"
	"github.com/pfisterer/llm-management-api/internal/cluster/gpu"
	"github.com/pfisterer/llm-management-api/internal/cluster/manyfiles"
	"github.com/pfisterer/llm-management-api/internal/webserver"
)

type Config struct {
	DevMode bool
	// DevAuthUser is who a request without a bearer is in development mode (DEV_AUTH_USER); other people are reached with X-Act-As.
	DevAuthUser string
	Bind        string

	OIDCIssuerURL string
	OIDCClientID  string
	OIDCJWKSURL   string

	RoleProviderType    string // http | mock
	RoleProviderURL     string
	RoleProviderToken   string
	RoleProviderTimeout time.Duration

	DBType             string // memory | postgres
	DBConnectionString string

	// Role-provider tokens (user:<email>, group:<id>) whose holders are admins (who are fleet-admins too) and fleet-admins; everybody else is a plain user.
	AdminTokens      []string
	FleetAdminTokens []string
	TokenCacheTTL    time.Duration

	ChatURL string
	// Public OpenAI-compatible base URL (…/v1), shown to users.
	APIURL string
	// LiteLLM admin UI (autologin link), shown to admins only.
	AdminUIURL string

	LiteLLMURL string
	// Inference gateway: the chat exchange and the classification probes go here.
	LiteLLMGatewayURL string
	// Shared LiteLLM UI account, for the autologin.
	LiteLLMUIUsername, LiteLLMUIPassword string
	// modelAliases and aliasProbes from the inventory (JSON).
	AliasesJSON, AliasProbesJSON string
	ChatBind, AdminLoginBind     string
	// ChatExchangeToken is the shared secret LibreChat sends to the chat exchange (as its API key, Authorization: Bearer); empty = the exchange refuses everything.
	ChatExchangeToken string
	// ChatUIBind is the chat UI's side channel (ChatUIRouter: which model answered, for the DHBW bar in LibreChat), reached through an ingress path on LibreChat's host name; LibreChatJWTSecret is LibreChat's JWT_SECRET, with which it checks LibreChat's access tokens (empty = the side channel refuses everything). ChatServedRetentionDays is how long the records of who got which model are kept.
	ChatUIBind              string
	LibreChatJWTSecret      string
	ChatServedRetentionDays int
	// ChatModelSourcesJSON is the maintained table served model -> Hugging Face repository for the bar's links (CHAT_MODEL_SOURCES, JSON object).
	ChatModelSourcesJSON string

	FleetJSON, WireGuardJSON                        string
	MachineBind                                     string
	ScriptsDir, ProfileTemplate, PackageDir, Readme string
	LiteLLMMasterKey                                string
	MaxKeysPerUser                                  int
	// MetricsBind is the listener of GET /metrics (fleet view for the in-cluster Prometheus agent); empty = off.
	MetricsBind string

	// GPU part (environments from Git, JupyterHub servers in the GPU cluster).
	GPU gpu.Config
	// GPUFleet switches the GPU administration on (GPU_FLEET, JSON).
	GPUFleet GPUFleetConfig
	// Listener for JupyterHub's access questions (GPU part), and its token.
	GPUHubBind  string
	GPUHubToken string
	// PyPICacheURL is the sessions' PyPI cache without a path (aiaas-deployment tasks/pypi-cache.yaml); batch jobs get it as their index while it is healthy. Empty = none.
	PyPICacheURL string
	// GroupDirsRemove: the folders of removed workspace groups are removed from the fileserver (fileserver.go, WORKSPACE_GROUP_DIRS_REMOVE, default off: the loop only logs what it would remove).
	GroupDirsRemove bool
	// Fileserver (docs/plan-fileserver-smb.md in aiaas-deployment): the agent's URL (https://<address>:8443), its bearer token and its self-signed certificate (PEM), and the address the nodes mount from; empty URL = no fileserver and so no workspace storage (no batch jobs, no files pods, servers start with an empty home). Needs WorkspaceCredentialsKey (seals the sessions' passwords).
	FileserverURL     string
	FileserverToken   string
	FileserverCA      string
	FileserverAddress string
	// Notification service (pdns-bwcloud/notifications): URL and service token; empty URL = nothing is sent. ManyFiles is the rule for directories with many files on the fileserver (internal/cluster/manyfiles): MANY_FILES_NOTIFY off, log (default: only logs what it would send) or on.
	NotifyURL   string
	NotifyToken string
	ManyFiles   manyfiles.Config
	// Workspaces (docs/bauplan.md, Stufe 4): profile catalogue and GPU classes as JSON (workspace.Config); empty = defaults from the GPU part.
	WorkspacesJSON string
	// WorkspaceCredentialsKey seals the projects' tokens for private repositories and registries (base64, 32 bytes); empty = no credentials.
	WorkspaceCredentialsKey string
	// WorkspaceCredentialsKeyPrevious is the key before a change (base64, 32 bytes): at the start everything only it opens (the projects' tokens, the sessions' passwords) is sealed again with WorkspaceCredentialsKey; empty = no change. Remove it once the new version has run.
	WorkspaceCredentialsKeyPrevious string
	// WorkspaceImageMaxGB is the size (compressed, GB) above which a project image is refused when saved (admins may save larger ones); WorkspaceImageHintGB the size from which it gets a hint.
	WorkspaceImageMaxGB  float64
	WorkspaceImageHintGB float64
	// HarborScanUser and HarborScanToken read Harbor's vulnerability scans of project images (a robot account that may read artifacts and scans); empty = anonymously, which suffices for the public projects.
	HarborScanUser  string
	HarborScanToken string
	// ImageCleanup deletes the images of environments that are gone from the Harbor project envs: IMAGE_CLEANUP_ENABLED, IMAGE_CLEANUP_DRY_RUN (only log what would go), IMAGE_CLEANUP_MIN_AGE_DAYS (an artifact pushed or pulled more recently stays), IMAGE_CLEANUP_INTERVAL_MINUTES. Deleting needs the robot account HarborCleanupUser/HarborCleanupToken (list and delete on repositories and artifacts in envs); without it the cleanup stays a dry run.
	ImageCleanup              gpu.ImageCleanupConfig
	HarborCleanupUser         string
	HarborCleanupToken        string
	HarborPrivateCleanupUser  string
	HarborPrivateCleanupToken string
	// Budget tree (docs/bauplan.md, Stufe 8): its token for /v1/tree (empty = off) and where people get a project. The LLM tokens, rate limits and extra models come from the tree's projects, one pool (a LiteLLM team) per project.
	TreeToken      string
	SelfServiceURL string
	// BudgetTreeAPIURL is the budget tree's API (openstack-management-api, BUDGET_TREE_API_URL): a person without any LLM pool gets their personal LLM project there (POST /v1/areas/llm/auto-project, with their own sign-in) when they create an API key, an app fetches their key or they chat; empty = off. LLMAutoProjectWait is how long such a request waits for the project to arrive here (LLM_AUTO_PROJECT_WAIT_SECONDS).
	BudgetTreeAPIURL   string
	LLMAutoProjectWait time.Duration
	// ProjectWebhookSecret is the bearer token of the budget tree's "project changed" webhook (POST /v1/hooks/project-changed, PROJECT_WEBHOOK_SECRET, at least 32 characters; the tree's LLM_PROJECT_WEBHOOK_SECRET); empty = route off.
	ProjectWebhookSecret string
	// Apps are the server-side applications that fetch their LLM key, or with user_keys a person's, with their own token (APP_KEYS, see webserver.ParseApps); none = off.
	Apps map[string]webserver.AppConfig
	// Requests and tokens per minute of a project for which the tree sets none, and the model groups every project may use.
	LLMDefaultRPM int
	LLMDefaultTPM int
	LLMBaseModels []string
	// Every key's short-term safety budget: this share of its project's budget per window.
	LLMKeyBudgetShare float64
	// The usage profiles of the LLM gateway (GET /v1/usage-profiles): whether they are computed at all (USAGE_PROFILES_ENABLED, default false; off, the endpoint answers 503 and the estimator uses its own profiles), the connection to LiteLLM's database in which the spend logs are aggregated (USAGE_PROFILES_DB_CONNECTION_STRING, a role that may read "LiteLLM_SpendLogs"; empty = off), the bound of that query, the days of spend logs (0 = off), the distinct keys a figure needs, the hours between two computations.
	UsageProfilesEnabled      bool
	UsageProfileDBConnection  string
	UsageProfileQueryTimeout  time.Duration
	UsageProfileDays          int
	UsageProfileMinKeys       int
	UsageProfileIntervalHours int
	// LLMDollarsPerMTokens is the reference price of a million tokens in LiteLLM's money (keys.DollarsPerMTokens).
	LLMDollarsPerMTokens float64
	LLMKeyBudgetWindow   string
	// How often LiteLLM's teams (one per project), quotas and keys are brought in step with the tree (besides right after each change from the tree).
	BudgetSyncInterval time.Duration

	// Personal API tokens (aiaas_…) for the management API, as in dynamic-zones and openstack-management-api: the lifetime when a request names none (API_TOKEN_TTL_HOURS), the longest one may ask for (API_TOKEN_MAX_TTL_HOURS), whether tokens without expiry may be issued at all (API_TOKEN_ALLOW_NEVER_EXPIRES, off) and how many valid tokens a person may hold (MAX_API_TOKENS_PER_USER).
	APITokenTTLHours          int
	APITokenMaxTTLHours       int
	APITokenAllowNeverExpires bool
	MaxAPITokensPerUser       int

	// Research log of the GPU cluster's workloads (internal/research): the key of the people's pseudonyms (RESEARCH_PSEUDONYM_KEY, HMAC-SHA256; empty = no person recorded at all) and how long rows are kept (RESEARCH_RETENTION_DAYS, default 730; 0 = no rows, the sampler still runs for the "gpu kernel ended" log).
	ResearchPseudonymKey  string
	ResearchRetentionDays int
}

// GPUFleetConfig is GPU_FLEET.
type GPUFleetConfig struct {
	Enabled bool `json:"enabled"`
	gpu.FleetConfig
}

func LoadConfig() (Config, error) {
	devMode := strings.EqualFold(envconf.String("API_MODE", "production"), "development")
	if devMode {
		// Local runs read .env; production gets its environment from the chart.
		if err := godotenv.Overload(".env"); err != nil && !os.IsNotExist(err) {
			return Config{}, fmt.Errorf(".env: %w", err)
		}
	}
	cfg := Config{
		DevMode:                 devMode,
		DevAuthUser:             envconf.String("DEV_AUTH_USER", "root.admin@uni.example"),
		Bind:                    envconf.String("API_BIND", ":8086"),
		OIDCIssuerURL:           envconf.String("OIDC_ISSUER_URL", ""),
		OIDCClientID:            envconf.String("OIDC_CLIENT_ID", ""),
		OIDCJWKSURL:             envconf.String("OIDC_JWKS_URL", ""),
		RoleProviderType:        strings.ToLower(envconf.String("ROLE_PROVIDER_TYPE", "http")),
		RoleProviderURL:         envconf.String("ROLE_PROVIDER_URL", ""),
		RoleProviderToken:       envconf.String("ROLE_PROVIDER_TOKEN", ""),
		RoleProviderTimeout:     time.Duration(envconf.Int("ROLE_PROVIDER_TIMEOUT_SECONDS", 5)) * time.Second,
		DBType:                  strings.ToLower(envconf.String("DB_TYPE", "memory")),
		DBConnectionString:      envconf.String("DB_CONNECTION_STRING", ""),
		AdminTokens:             envconf.StringSlice("ADMIN_TOKENS", nil, strings.ToLower),
		FleetAdminTokens:        envconf.StringSlice("FLEET_ADMIN_TOKENS", nil, strings.ToLower),
		TokenCacheTTL:           time.Duration(envconf.Int("TOKEN_CACHE_SECONDS", 60)) * time.Second,
		ChatURL:                 envconf.String("CHAT_URL", ""),
		APIURL:                  envconf.String("API_URL", ""),
		AdminUIURL:              envconf.String("ADMIN_UI_URL", ""),
		LiteLLMURL:              envconf.String("LITELLM_URL", ""),
		LiteLLMGatewayURL:       envconf.String("LITELLM_GATEWAY_URL", ""),
		LiteLLMUIUsername:       envconf.String("LITELLM_UI_USERNAME", ""),
		LiteLLMUIPassword:       envconf.String("LITELLM_UI_PASSWORD", ""),
		AliasesJSON:             envconf.String("ALIASES", "{}"),
		AliasProbesJSON:         envconf.String("ALIAS_PROBES", "{}"),
		ChatBind:                envconf.String("CHAT_BIND", ":8089"),
		ChatExchangeToken:       envconf.String("CHAT_EXCHANGE_TOKEN", ""),
		ChatUIBind:              envconf.String("CHAT_UI_BIND", ":8093"),
		LibreChatJWTSecret:      envconf.String("LIBRECHAT_JWT_SECRET", ""),
		ChatServedRetentionDays: envconf.Int("CHAT_SERVED_RETENTION_DAYS", 30),
		ChatModelSourcesJSON:    envconf.String("CHAT_MODEL_SOURCES", "{}"),
		AdminLoginBind:          envconf.String("ADMIN_LOGIN_BIND", ":8090"),
		LiteLLMMasterKey:        envconf.String("LITELLM_MASTER_KEY", ""),
		MaxKeysPerUser:          envconf.Int("MAX_KEYS_PER_USER", 5),
		FleetJSON:               envconf.String("FLEET", ""),
		WireGuardJSON:           envconf.String("WIREGUARD", ""),
		MachineBind:             envconf.String("MACHINE_BIND", ":8087"),
		MetricsBind:             envconf.String("METRICS_BIND", ":8092"),
		ScriptsDir:              envconf.String("FLEET_SCRIPTS_DIR", ""),
		ProfileTemplate:         envconf.String("FLEET_PROFILE_TEMPLATE", ""),
		PackageDir:              envconf.String("FLEET_PACKAGE_DIR", ""),
		Readme:                  envconf.String("FLEET_README", ""),
	}
	cfg.GPU = gpu.Config{
		Enabled:        strings.EqualFold(envconf.String("GPU_ENABLED", "false"), "true"),
		KubeAPIURL:     envconf.String("GPU_KUBE_API_URL", ""),
		KubeToken:      envconf.String("GPU_KUBE_TOKEN", ""),
		KubeCA:         envconf.String("GPU_KUBE_CA", ""),
		BuildNamespace: envconf.String("GPU_BUILD_NAMESPACE", gpu.DefaultBuildNamespace),
		Registry:       envconf.String("GPU_REGISTRY", ""),
		EnvsProject:    envconf.String("GPU_ENVS_PROJECT", gpu.DefaultEnvsProject),
		BuilderImage:   envconf.String("GPU_BUILDER_IMAGE", ""),
		BuilderSecret:  envconf.String("GPU_BUILDER_SECRET", gpu.DefaultBuilderSecret),
		// Builds from private repositories (gpu.Config.PrivateBuilds): the private Harbor project, the builder's secret in the build namespace and the pull robot the projects' pull secrets carry.
		PrivateEnvsProject:   envconf.String("GPU_PRIVATE_ENVS_PROJECT", ""),
		PrivateBuilderSecret: envconf.String("GPU_PRIVATE_BUILDER_SECRET", gpu.DefaultPrivateBuilderSecret),
		PrivatePullUser:      envconf.String("GPU_PRIVATE_PULL_USER", ""),
		PrivatePullToken:     envconf.String("GPU_PRIVATE_PULL_TOKEN", ""),
		BuildPlatforms:       envconf.StringSlice("GPU_BUILD_PLATFORMS", []string{"amd64"}, strings.ToLower),
		IndexImage:           envconf.String("GPU_INDEX_IMAGE", ""),
		GitHosts:             envconf.StringSlice("GPU_GIT_HOSTS", gpu.DefaultGitHosts(), strings.ToLower),
		JupyterURL:           strings.TrimRight(envconf.String("JUPYTERHUB_URL", ""), "/"),
		JupyterAPIToken:      envconf.String("JUPYTERHUB_API_TOKEN", ""),

		InferenceURL:       envconf.String("GPU_INFERENCE_URL", ""),
		InferenceAPIKey:    envconf.String("GPU_INFERENCE_API_KEY", ""),
		InferenceNamespace: envconf.String("GPU_INFERENCE_NAMESPACE", gpu.DefaultInferenceNamespace),
		WorkspaceNamespace: envconf.String("GPU_WORKSPACE_NAMESPACE", gpu.DefaultWorkspaceNamespace),
		EgressGuard:        envconf.String("GPU_EGRESS_GUARD", ""),
		Kernels:            gpu.KernelConfig{Queue: envconf.String("GPU_KERNEL_QUEUE", ""), NoGPU: envconf.Bool("GPU_KERNEL_NO_GPU", false)},
		Jobs:               gpu.JobConfig{InitImage: envconf.String("GPU_JOB_INIT_IMAGE", ""), GraceSeconds: envconf.Int("GPU_JOB_GRACE_SECONDS", 0)},
	}
	// GPU administration: {"enabled": true, "reserveCPU": 1, "reserveMemoryGi": 2, "inference": {…}}.
	if raw := envconf.String("GPU_FLEET", ""); raw != "" {
		if err := json.Unmarshal([]byte(raw), &cfg.GPUFleet); err != nil {
			return Config{}, fmt.Errorf("GPU_FLEET: %w", err)
		}
	}
	cfg.GPUHubBind = envconf.String("GPU_HUB_BIND", ":8091")
	cfg.WorkspacesJSON = envconf.String("WORKSPACES", "")
	cfg.WorkspaceCredentialsKey = envconf.String("WORKSPACE_CREDENTIALS_KEY", "")
	cfg.WorkspaceCredentialsKeyPrevious = envconf.String("WORKSPACE_CREDENTIALS_KEY_PREVIOUS", "")
	cfg.HarborScanUser = envconf.String("HARBOR_SCAN_USER", "")
	cfg.HarborScanToken = envconf.String("HARBOR_SCAN_TOKEN", "")
	cfg.ImageCleanup = gpu.ImageCleanupConfig{
		Enabled:  envconf.Bool("IMAGE_CLEANUP_ENABLED", true),
		DryRun:   envconf.Bool("IMAGE_CLEANUP_DRY_RUN", true),
		MinAge:   time.Duration(envconf.Int("IMAGE_CLEANUP_MIN_AGE_DAYS", 7)) * 24 * time.Hour,
		Interval: time.Duration(envconf.Int("IMAGE_CLEANUP_INTERVAL_MINUTES", 60)) * time.Minute,
	}
	cfg.HarborCleanupUser = envconf.String("HARBOR_CLEANUP_USER", "")
	cfg.HarborCleanupToken = envconf.String("HARBOR_CLEANUP_TOKEN", "")
	// The same for the private project of builds from private repositories (robot$envs-private+cleanup); without it the cleanup leaves that project alone.
	cfg.HarborPrivateCleanupUser = envconf.String("HARBOR_PRIVATE_CLEANUP_USER", "")
	cfg.HarborPrivateCleanupToken = envconf.String("HARBOR_PRIVATE_CLEANUP_TOKEN", "")
	for name, dst := range map[string]*float64{"WORKSPACE_IMAGE_MAX_GB": &cfg.WorkspaceImageMaxGB, "WORKSPACE_IMAGE_HINT_GB": &cfg.WorkspaceImageHintGB} {
		if raw := envconf.String(name, ""); raw != "" {
			v, err := strconv.ParseFloat(raw, 64)
			if err != nil || v < 0 {
				return Config{}, fmt.Errorf("%s is not a size in GB: %q", name, raw)
			}
			*dst = v
		}
	}
	cfg.GPUHubToken = envconf.String("GPU_HUB_TOKEN", "")
	cfg.PyPICacheURL = strings.TrimRight(envconf.String("PYPI_CACHE_URL", ""), "/")
	cfg.GroupDirsRemove = envconf.Bool("WORKSPACE_GROUP_DIRS_REMOVE", false)
	cfg.FileserverURL = envconf.String("FILESERVER_URL", "")
	cfg.FileserverToken = envconf.String("FILESERVER_TOKEN", "")
	cfg.FileserverCA = envconf.String("FILESERVER_CA", "")
	cfg.FileserverAddress = envconf.String("FILESERVER_ADDRESS", "")
	cfg.NotifyURL = strings.TrimRight(envconf.String("NOTIFY_URL", ""), "/")
	cfg.NotifyToken = envconf.String("NOTIFY_TOKEN", "")
	cfg.ManyFiles = manyfiles.Config{
		Mode:          envconf.String("MANY_FILES_NOTIFY", manyfiles.ModeLog),
		MinRead:       envconf.Int("MANY_FILES_MIN_READ", 100),
		EscalateHours: envconf.Int("MANY_FILES_ESCALATE_HOURS", 336),
		Homepage:      envconf.String("MANY_FILES_HOMEPAGE", "https://dhbw.cloud"),
	}
	cfg.TreeToken = envconf.String("TREE_API_TOKEN", "")
	apps, err := webserver.ParseApps(envconf.String("APP_KEYS", ""))
	if err != nil {
		return Config{}, err
	}
	cfg.Apps = apps
	cfg.UsageProfilesEnabled = envconf.Bool("USAGE_PROFILES_ENABLED", false)
	cfg.UsageProfileDBConnection = envconf.String("USAGE_PROFILES_DB_CONNECTION_STRING", "")
	cfg.UsageProfileQueryTimeout = time.Duration(max(envconf.Int("USAGE_PROFILES_QUERY_TIMEOUT_SECONDS", 600), 1)) * time.Second
	cfg.UsageProfileDays = envconf.Int("USAGE_PROFILES_DAYS", 14)
	cfg.UsageProfileMinKeys = max(envconf.Int("USAGE_PROFILES_MIN_KEYS", 5), 1)
	cfg.UsageProfileIntervalHours = max(envconf.Int("USAGE_PROFILES_INTERVAL_HOURS", 24), 1)
	cfg.LLMDefaultRPM = envconf.Int("LLM_DEFAULT_RPM", 60)
	cfg.LLMDefaultTPM = envconf.Int("LLM_DEFAULT_TPM", 200000)
	cfg.LLMBaseModels = envconf.StringSlice("LLM_BASE_MODELS", []string{"chat-default", "chat-fast", "code", "agent", "embedding"})
	cfg.LLMKeyBudgetWindow = envconf.String("LLM_KEY_BUDGET_WINDOW", "4h")
	share, err := strconv.ParseFloat(envconf.String("LLM_KEY_BUDGET_SHARE", "0.05"), 64)
	if err != nil {
		return Config{}, fmt.Errorf("LLM_KEY_BUDGET_SHARE is not a number: %w", err)
	}
	cfg.LLMKeyBudgetShare = share
	price, err := strconv.ParseFloat(envconf.String("LLM_DOLLARS_PER_MTOKENS", "0.5"), 64)
	if err != nil {
		return Config{}, fmt.Errorf("LLM_DOLLARS_PER_MTOKENS is not a number: %w", err)
	}
	cfg.LLMDollarsPerMTokens = price
	cfg.SelfServiceURL = envconf.String("SELF_SERVICE_URL", "")
	cfg.BudgetTreeAPIURL = strings.TrimRight(envconf.String("BUDGET_TREE_API_URL", ""), "/")
	cfg.LLMAutoProjectWait = time.Duration(envconf.Int("LLM_AUTO_PROJECT_WAIT_SECONDS", 20)) * time.Second
	cfg.ProjectWebhookSecret = strings.TrimSpace(envconf.String("PROJECT_WEBHOOK_SECRET", ""))
	cfg.BudgetSyncInterval = time.Duration(envconf.Int("BUDGET_SYNC_SECONDS", 600)) * time.Second
	cfg.APITokenTTLHours = envconf.Int("API_TOKEN_TTL_HOURS", 24)
	cfg.APITokenMaxTTLHours = envconf.Int("API_TOKEN_MAX_TTL_HOURS", 365*24)
	cfg.APITokenAllowNeverExpires = envconf.Bool("API_TOKEN_ALLOW_NEVER_EXPIRES", false)
	cfg.MaxAPITokensPerUser = envconf.Int("MAX_API_TOKENS_PER_USER", 10)
	cfg.ResearchPseudonymKey = envconf.String("RESEARCH_PSEUDONYM_KEY", "")
	cfg.ResearchRetentionDays = envconf.Int("RESEARCH_RETENTION_DAYS", 730)
	return cfg, cfg.validate()
}

func (c Config) validate() error {
	var missing []string
	switch c.ManyFiles.Mode {
	case "", manyfiles.ModeOff, manyfiles.ModeLog, manyfiles.ModeOn: // "" (a Config built in code) is off
	default:
		return fmt.Errorf("MANY_FILES_NOTIFY must be off, log or on, not %q", c.ManyFiles.Mode)
	}
	if c.ManyFiles.EscalateHours < 0 || c.ManyFiles.EscalateHours > 8760 {
		return fmt.Errorf("MANY_FILES_ESCALATE_HOURS must be between 0 and 8760")
	}
	if c.NotifyURL != "" && c.NotifyToken == "" {
		missing = append(missing, "NOTIFY_TOKEN")
	}
	if !c.DevMode {
		if c.OIDCIssuerURL == "" {
			missing = append(missing, "OIDC_ISSUER_URL")
		}
		if c.OIDCClientID == "" {
			missing = append(missing, "OIDC_CLIENT_ID")
		}
		if c.DBType != "postgres" {
			return fmt.Errorf("DB_TYPE must be postgres outside development mode (got %q)", c.DBType)
		}
		if c.RoleProviderType != "http" {
			return fmt.Errorf("ROLE_PROVIDER_TYPE must be http outside development mode (got %q)", c.RoleProviderType)
		}
	}
	if c.RoleProviderType == "http" && (c.RoleProviderURL == "" || c.RoleProviderToken == "") {
		missing = append(missing, "ROLE_PROVIDER_URL/ROLE_PROVIDER_TOKEN")
	}
	if c.DBType == "postgres" && c.DBConnectionString == "" {
		missing = append(missing, "DB_CONNECTION_STRING")
	}
	if c.LiteLLMURL == "" || c.LiteLLMMasterKey == "" {
		missing = append(missing, "LITELLM_URL/LITELLM_MASTER_KEY")
	}
	if c.LLMKeyBudgetWindow == "" {
		missing = append(missing, "LLM_KEY_BUDGET_WINDOW")
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing configuration: %s", strings.Join(missing, ", "))
	}
	if c.LLMDollarsPerMTokens <= 0 {
		return fmt.Errorf("LLM_DOLLARS_PER_MTOKENS must be more than 0 (got %v)", c.LLMDollarsPerMTokens)
	}
	if c.LLMKeyBudgetShare <= 0 || c.LLMKeyBudgetShare > 1 {
		return fmt.Errorf("LLM_KEY_BUDGET_SHARE must be more than 0 and at most 1 (got %v)", c.LLMKeyBudgetShare)
	}
	if c.LLMDefaultRPM < 0 || c.LLMDefaultTPM < 0 {
		return fmt.Errorf("LLM_DEFAULT_RPM and LLM_DEFAULT_TPM must not be negative")
	}
	if c.MaxKeysPerUser < 1 || c.MaxKeysPerUser > maxKeysPerUserLimit {
		return fmt.Errorf("MAX_KEYS_PER_USER must be between 1 and %d (got %d)", maxKeysPerUserLimit, c.MaxKeysPerUser)
	}
	if c.APITokenMaxTTLHours < 1 {
		return fmt.Errorf("API_TOKEN_MAX_TTL_HOURS must be at least 1 (got %d): an API token's lifetime is always bounded, a token without expiry is API_TOKEN_ALLOW_NEVER_EXPIRES' decision", c.APITokenMaxTTLHours)
	}
	if c.APITokenTTLHours < 1 || c.APITokenTTLHours > c.APITokenMaxTTLHours {
		return fmt.Errorf("API_TOKEN_TTL_HOURS must be between 1 and API_TOKEN_MAX_TTL_HOURS (%d) (got %d)", c.APITokenMaxTTLHours, c.APITokenTTLHours)
	}
	if c.MaxAPITokensPerUser < 1 || c.MaxAPITokensPerUser > maxAPITokensPerUserLimit {
		return fmt.Errorf("MAX_API_TOKENS_PER_USER must be between 1 and %d (got %d)", maxAPITokensPerUserLimit, c.MaxAPITokensPerUser)
	}
	if c.BudgetTreeAPIURL != "" {
		if u, err := url.Parse(c.BudgetTreeAPIURL); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			return fmt.Errorf("BUDGET_TREE_API_URL must be an http(s) URL (got %q)", c.BudgetTreeAPIURL)
		}
		if c.LLMAutoProjectWait < time.Second || c.LLMAutoProjectWait > 60*time.Second {
			return fmt.Errorf("LLM_AUTO_PROJECT_WAIT_SECONDS must be between 1 and 60 (got %v)", c.LLMAutoProjectWait.Seconds())
		}
	}
	if c.ProjectWebhookSecret != "" && len(c.ProjectWebhookSecret) < projectWebhookSecretMinLen {
		return fmt.Errorf("PROJECT_WEBHOOK_SECRET must be at least %d characters: the route is on the public API host, the secret is its only protection", projectWebhookSecretMinLen)
	}
	if c.ResearchRetentionDays < 0 {
		return fmt.Errorf("RESEARCH_RETENTION_DAYS must not be negative (got %d)", c.ResearchRetentionDays)
	}
	if c.ResearchPseudonymKey != "" && len(c.ResearchPseudonymKey) < 16 {
		return fmt.Errorf("RESEARCH_PSEUDONYM_KEY must be at least 16 characters: a short key makes the pseudonyms guessable from the e-mail addresses")
	}
	if s, ok := windowSeconds(c.LLMKeyBudgetWindow); !ok || s > 30*24*3600 {
		return fmt.Errorf("LLM_KEY_BUDGET_WINDOW must be a duration like 4h or 1d of at most 30d, the pool's window (got %q)", c.LLMKeyBudgetWindow)
	}
	return c.GPU.Validate()
}

// projectWebhookSecretMinLen is the shortest PROJECT_WEBHOOK_SECRET accepted, as for the apps' tokens.
const projectWebhookSecretMinLen = 32

// maxKeysPerUserLimit bounds MAX_KEYS_PER_USER: every key of a person is one more secret that can leak and one more short-term budget on the same pool, and the key list is reconciled with LiteLLM on every request.
const maxKeysPerUserLimit = 20

// maxAPITokensPerUserLimit bounds MAX_API_TOKENS_PER_USER: every token is one more credential that can leak, and the list is read on every token creation.
const maxAPITokensPerUserLimit = 50

// keyWindowRE is a LiteLLM budget duration in seconds, minutes, hours or days, as LiteLLM's duration_in_seconds reads it.
var keyWindowRE = regexp.MustCompile(`^([1-9][0-9]{0,5})([smhd])$`)

// windowSeconds is the length of a LiteLLM budget duration; ok is false for anything LiteLLM would not read as one. A window LiteLLM rejects would make every key creation and every key sync fail, a window longer than the pool's would not bound a key at all.
func windowSeconds(w string) (int, bool) {
	m := keyWindowRE.FindStringSubmatch(w)
	if m == nil {
		return 0, false
	}
	n, _ := strconv.Atoi(m[1])
	return n * map[string]int{"s": 1, "m": 60, "h": 3600, "d": 86400}[m[2]], true
}
