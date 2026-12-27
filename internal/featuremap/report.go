package featuremap

type Role string

const (
	Public   Role = "public"
	SignedIn Role = "signed-in"
	Admin    Role = "admin"
)

type VerifyReport struct {
	Passed         bool             `json:"passed"`
	Failures       int              `json:"failures"`
	Routes         int              `json:"routes"`
	UnmappedRoutes []string         `json:"unmapped_routes"`
	Features       []FeatureResult  `json:"features"`
	Selected       []string         `json:"selected"`
	Errors         []string         `json:"errors"`
	Browser        *BrowserManifest `json:"browser,omitempty"`
}

type FeatureResult struct {
	Name      string        `json:"name"`
	Role      Role          `json:"role"`
	Cacheable bool          `json:"cacheable"`
	Passed    bool          `json:"passed"`
	Routes    []string      `json:"routes"`
	Visits    []VisitResult `json:"visits"`
	Cache     []CacheResult `json:"cache"`
	Leaks     []LeakResult  `json:"leaks"`
	Errors    []string      `json:"errors"`
}

type VisitResult struct {
	Path    string `json:"path"`
	Role    Role   `json:"role"`
	Status  int    `json:"status"`
	Allowed bool   `json:"allowed"`
	Passed  bool   `json:"passed"`
	Error   string `json:"error,omitempty"`
}

type CacheResult struct {
	Path   string `json:"path"`
	Passed bool   `json:"passed"`
	Error  string `json:"error,omitempty"`
}

type LeakResult struct {
	Path   string `json:"path"`
	Role   Role   `json:"role"`
	Passed bool   `json:"passed"`
	Error  string `json:"error,omitempty"`
}

type Viewport struct {
	Name   string `json:"name"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
	Mobile bool   `json:"mobile"`
}

type BrowserManifest struct {
	Passed    bool                 `json:"passed"`
	Failures  int                  `json:"failures"`
	Viewports []Viewport           `json:"viewports"`
	Checks    []BrowserCheckResult `json:"checks"`
}

type BrowserCheckResult struct {
	Feature        string   `json:"feature"`
	Role           Role     `json:"role"`
	Path           string   `json:"path"`
	Viewport       string   `json:"viewport"`
	Status         int      `json:"status"`
	Passed         bool     `json:"passed"`
	Screenshot     string   `json:"screenshot,omitempty"`
	JSErrors       []string `json:"js_errors"`
	ConsoleErrors  []string `json:"console_errors"`
	FailedRequests []string `json:"failed_requests"`
	Errors         []string `json:"errors"`
}

const VerifyJSONPrefix = "GANTRY_VERIFY_JSON:"
