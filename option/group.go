package option

import (
	"maps"
	"math"
	"slices"

	"github.com/sagernet/sing/common/json/badoption"

	E "github.com/sagernet/sing/common/exceptions"
)

type SelectorOutboundOptions struct {
	Outbounds                 []string           `json:"outbounds" reference:"outbound"`
	Default                   string             `json:"default,omitempty" reference:"outbound"`
	InterruptExistConnections bool               `json:"interrupt_exist_connections,omitempty"`
	PreferDomain              bool               `json:"prefer_domain,omitempty"`
	OverrideIP                *OverrideIPOptions `json:"override_ip,omitempty"`
}

type URLTestOutboundOptions struct {
	Outbounds                 []string           `json:"outbounds" reference:"outbound"`
	URL                       string             `json:"url,omitempty"`
	Interval                  badoption.Duration `json:"interval,omitempty"`
	Tolerance                 uint16             `json:"tolerance,omitempty"`
	IdleTimeout               badoption.Duration `json:"idle_timeout,omitempty"`
	InterruptExistConnections bool               `json:"interrupt_exist_connections,omitempty"`
	PreferDomain              bool               `json:"prefer_domain,omitempty"`
	OverrideIP                *OverrideIPOptions `json:"override_ip,omitempty"`
	LatencyMode               string             `json:"latency_mode,omitempty"`
	LatencyOffset             map[string]int32   `json:"latency_offset,omitempty"`
}

// CheckLatencyOffset rejects a latency_offset key that is not one of the
// group's members, so that a misspelt tag is a configuration error instead of
// an offset that silently never applies.
func CheckLatencyOffset(offsets map[string]int32, members []string) error {
	for tag := range offsets {
		if !slices.Contains(members, tag) {
			return E.New("latency_offset: ", tag, " is not a member of the group")
		}
	}
	return nil
}

// Values of LatencyMode in the urltest and loadbalance groups. URL test
// latency, the default, comes from periodic HTTP probes. Session latency is
// the live latency of the connection an outbound would use for a new dial,
// read at every dial, so the member is chosen per connection.
const (
	LatencyModeURLTest = "url_test"
	LatencyModeSession = "session"
)

// CheckLatencyMode rejects an unknown latency_mode.
func CheckLatencyMode(mode string) error {
	switch mode {
	case "", LatencyModeURLTest, LatencyModeSession:
		return nil
	default:
		return E.New("unsupported latency_mode: ", mode)
	}
}

// LoadBalanceWeightedDelayOptions is deprecated in favour of Sorter, which
// expresses the same blend of recent and historical delay with time based
// windows instead of a sample count.
type LoadBalanceWeightedDelayOptions struct {
	Window       int    `json:"window,omitempty"`
	WindowWeight uint16 `json:"window_weight,omitempty"`
	LastWeight   uint16 `json:"last_weight,omitempty"`
}

// LoadBalanceSorterKeys is the closed set of keys accepted by
// LoadBalanceOutboundOptions.Sorter. The ranking implementation in
// protocol/group holds the matching table of how each key is measured, and a
// test there keeps the two in step.
var LoadBalanceSorterKeys = []string{
	"latency",
	"latency_avg_1m",
	"latency_avg_5m",

	"client_rtt",
	"client_rttvar",
	"client_loss_rate_30s",
	"client_loss_rate_1m",
	"client_loss_rate_5m",
	"client_delivery_rate",

	"server_rtt",
	"server_rttvar",
	"server_loss_rate_30s",
	"server_loss_rate_1m",
	"server_loss_rate_5m",
	"server_delivery_rate",
}

func loadBalanceSorterKeySet() map[string]bool {
	set := make(map[string]bool, len(LoadBalanceSorterKeys))
	for _, key := range LoadBalanceSorterKeys {
		set[key] = true
	}
	return set
}

type LoadBalanceOutboundOptions struct {
	PrimaryOutbounds          []string                         `json:"primary_outbounds" reference:"outbound"`
	BackupOutbounds           []string                         `json:"backup_outbounds,omitempty" reference:"outbound"`
	URL                       string                           `json:"url,omitempty"`
	Interval                  badoption.Duration               `json:"interval,omitempty"`
	Timeout                   badoption.Duration               `json:"timeout,omitempty"`
	IdleTimeout               badoption.Duration               `json:"idle_timeout,omitempty"`
	Tolerance                 uint16                           `json:"tolerance,omitempty"`
	Sorter                    map[string]float64               `json:"sorter,omitempty"`
	WeightedDelay             *LoadBalanceWeightedDelayOptions `json:"weighted_delay,omitempty"`
	TopN                      *LoadBalanceTopNOptions          `json:"top_n,omitempty"`
	Strategy                  string                           `json:"strategy,omitempty"`
	Hash                      *LoadBalanceHashOptions          `json:"hash,omitempty"`
	EmptyPoolAction           string                           `json:"empty_pool_action,omitempty"`
	InterruptExistConnections bool                             `json:"interrupt_exist_connections,omitempty"`
	PreferDomain              bool                             `json:"prefer_domain,omitempty"`
	OverrideIP                *OverrideIPOptions               `json:"override_ip,omitempty"`
	LatencyMode               string                           `json:"latency_mode,omitempty"`
	LatencyOffset             map[string]int32                 `json:"latency_offset,omitempty"`
	PeriodicProbe             string                           `json:"periodic_probe,omitempty"`
	EnableTime                map[string][]string              `json:"enable_time,omitempty"`
	EnableTimeZone            string                           `json:"enable_time_zone,omitempty"`
}

// Values of LoadBalanceOutboundOptions.PeriodicProbe: which members the
// group's own health checks probe every interval. A health check requested
// through the Clash API always probes every member.
const (
	PeriodicProbeAll  = "all"
	PeriodicProbePool = "pool"
	PeriodicProbeOff  = "off"
)

type LoadBalanceTopNOptions struct {
	Primary int `json:"primary,omitempty"`
	Backup  int `json:"backup,omitempty"`
}

type LoadBalanceHashOptions struct {
	KeyParts     []string `json:"key_parts,omitempty"`
	VirtualNodes int      `json:"virtual_nodes,omitempty"`
	OnEmptyKey   string   `json:"on_empty_key,omitempty"`
	KeySalt      string   `json:"key_salt,omitempty"`
}

func (o LoadBalanceOutboundOptions) Check() error {
	if err := CheckDestinationOverride(o.PreferDomain, o.OverrideIP); err != nil {
		return err
	}
	if len(o.PrimaryOutbounds) == 0 {
		return E.New("missing primary_outbounds")
	}
	if err := CheckLatencyMode(o.LatencyMode); err != nil {
		return err
	}
	for name, value := range map[string]badoption.Duration{
		"interval":     o.Interval,
		"timeout":      o.Timeout,
		"idle_timeout": o.IdleTimeout,
	} {
		if value < 0 {
			return E.New(name, " is negative")
		}
	}
	if o.TopN != nil && o.TopN.Primary < 0 {
		return E.New("top_n.primary is negative")
	}
	if o.Hash != nil && o.Hash.VirtualNodes < 0 {
		return E.New("hash.virtual_nodes is negative")
	}
	switch o.PeriodicProbe {
	case "", PeriodicProbeAll, PeriodicProbePool, PeriodicProbeOff:
	default:
		return E.New("unsupported periodic_probe: ", o.PeriodicProbe)
	}
	if o.Strategy != "" && o.Strategy != "consistent_hash" && o.Strategy != "random" {
		return E.New("unsupported strategy: ", o.Strategy)
	}
	if o.EmptyPoolAction != "" && o.EmptyPoolAction != "error" && o.EmptyPoolAction != "random" {
		return E.New("unsupported empty_pool_action: ", o.EmptyPoolAction)
	}
	if o.Hash != nil {
		if o.Hash.OnEmptyKey != "" && o.Hash.OnEmptyKey != "random" && o.Hash.OnEmptyKey != "error" {
			return E.New("unsupported hash.on_empty_key: ", o.Hash.OnEmptyKey)
		}
		for _, part := range o.Hash.KeyParts {
			switch part {
			case "src_ip", "matched_ruleset_or_etld":
				// valid
			default:
				return E.New("unsupported hash.key_parts entry: ", part)
			}
		}
	}
	if err := CheckLatencyOffset(o.LatencyOffset, slices.Concat(o.PrimaryOutbounds, o.BackupOutbounds)); err != nil {
		return err
	}
	if _, err := ParseEnableTime(o.EnableTime, slices.Concat(o.PrimaryOutbounds, o.BackupOutbounds)); err != nil {
		return err
	}
	if _, err := LoadEnableTimeZone(o.EnableTimeZone); err != nil {
		return err
	}
	// Check duplicate tags between primary and backup
	tagSet := make(map[string]bool)
	for _, tag := range o.PrimaryOutbounds {
		tagSet[tag] = true
	}
	for _, tag := range o.BackupOutbounds {
		if tagSet[tag] {
			return E.New("duplicate tag in primary and backup: ", tag)
		}
	}
	if o.TopN != nil && o.TopN.Backup != 0 {
		return E.New("top_n.backup is not supported")
	}
	if o.Sorter != nil {
		if o.WeightedDelay != nil {
			return E.New("sorter and weighted_delay are mutually exclusive; weighted_delay is deprecated")
		}
		if len(o.Sorter) == 0 {
			return E.New("sorter is empty")
		}
		keySet := loadBalanceSorterKeySet()
		var positive bool
		for key, weight := range o.Sorter {
			if !keySet[key] {
				return E.New("unsupported sorter key: ", key)
			}
			if math.IsNaN(weight) || math.IsInf(weight, 0) {
				return E.New("sorter key ", key, " has a non-finite weight")
			}
			if weight < 0 {
				return E.New("sorter key ", key, " has a negative weight")
			}
			if weight > 0 {
				positive = true
			}
		}
		if !positive {
			return E.New("sorter has no key with a positive weight")
		}
	}
	if o.WeightedDelay != nil {
		if o.WeightedDelay.Window < 0 {
			return E.New("weighted_delay.window is negative")
		}
		if o.WeightedDelay.Window == 0 {
			o.WeightedDelay.Window = 5
		}
		if o.WeightedDelay.WindowWeight == 0 {
			o.WeightedDelay.WindowWeight = 1
		}
		if o.WeightedDelay.LastWeight == 0 {
			o.WeightedDelay.LastWeight = 1
		}
		if o.WeightedDelay.Window > 64 {
			return E.New("weighted_delay.window is greater than 64")
		}
	}
	return nil
}

// SorterWeights returns the effective ranking weights: the configured sorter,
// or a deprecated weighted_delay translated into its sorter equivalent. It
// returns nil when neither is set, which means rank on the latest delay alone.
//
// weighted_delay blended the window average with the latest sample as
//
//	windowWeight/(windowWeight+lastWeight) * average + lastWeight/(...) * latest
//
// so it maps exactly onto latency_avg_5m and latency with those fractions. The
// blend is preserved but the window is not: weighted_delay counted samples,
// where latency_avg_5m covers a fixed five minutes.
//
// Call it after Check, which fills in the weighted_delay defaults.
func (o LoadBalanceOutboundOptions) SorterWeights() map[string]float64 {
	if len(o.Sorter) > 0 {
		weights := make(map[string]float64, len(o.Sorter))
		for key, weight := range o.Sorter {
			weights[key] = weight
		}
		return weights
	}
	if o.WeightedDelay == nil {
		return nil
	}
	windowWeight := float64(o.WeightedDelay.WindowWeight)
	lastWeight := float64(o.WeightedDelay.LastWeight)
	if windowWeight == 0 {
		windowWeight = 1
	}
	if lastWeight == 0 {
		lastWeight = 1
	}
	total := windowWeight + lastWeight
	return map[string]float64{
		"latency":        lastWeight / total,
		"latency_avg_5m": windowWeight / total,
	}
}

// LoadBalanceRuntimeOptions are the options of a loadbalance that can change
// while it runs, through the Clash API: every option but its members and the
// deprecated weighted_delay. Unlike LoadBalanceOutboundOptions every field is
// always encoded, so that reading them back shows each effective value.
type LoadBalanceRuntimeOptions struct {
	URL                       string                 `json:"url"`
	Interval                  badoption.Duration     `json:"interval"`
	Timeout                   badoption.Duration     `json:"timeout"`
	IdleTimeout               badoption.Duration     `json:"idle_timeout"`
	Tolerance                 uint16                 `json:"tolerance"`
	Sorter                    map[string]float64     `json:"sorter"`
	TopN                      LoadBalanceRuntimeTopN `json:"top_n"`
	Strategy                  string                 `json:"strategy"`
	Hash                      LoadBalanceRuntimeHash `json:"hash"`
	EmptyPoolAction           string                 `json:"empty_pool_action"`
	InterruptExistConnections bool                   `json:"interrupt_exist_connections"`
	PreferDomain              bool                   `json:"prefer_domain"`
	OverrideIP                *OverrideIPOptions     `json:"override_ip"`
	LatencyMode               string                 `json:"latency_mode"`
	LatencyOffset             map[string]int32       `json:"latency_offset"`
	PeriodicProbe             string                 `json:"periodic_probe"`
	EnableTime                map[string][]string    `json:"enable_time"`
	EnableTimeZone            string                 `json:"enable_time_zone"`
}

type LoadBalanceRuntimeTopN struct {
	Primary int `json:"primary"`
}

type LoadBalanceRuntimeHash struct {
	KeyParts     []string `json:"key_parts"`
	VirtualNodes int      `json:"virtual_nodes"`
	OnEmptyKey   string   `json:"on_empty_key"`
	KeySalt      string   `json:"key_salt"`
}

// LoadBalanceRuntimeFixedOptions are the loadbalance options a runtime update
// cannot change.
var LoadBalanceRuntimeFixedOptions = []string{"primary_outbounds", "backup_outbounds", "weighted_delay"}

// RuntimeOptions returns the options that can change, every map and list
// non-nil so that it encodes as empty rather than null.
func (o LoadBalanceOutboundOptions) RuntimeOptions() LoadBalanceRuntimeOptions {
	runtime := LoadBalanceRuntimeOptions{
		URL:                       o.URL,
		Interval:                  o.Interval,
		Timeout:                   o.Timeout,
		IdleTimeout:               o.IdleTimeout,
		Tolerance:                 o.Tolerance,
		Sorter:                    maps.Clone(o.Sorter),
		Strategy:                  o.Strategy,
		EmptyPoolAction:           o.EmptyPoolAction,
		InterruptExistConnections: o.InterruptExistConnections,
		PreferDomain:              o.PreferDomain,
		OverrideIP:                o.OverrideIP,
		LatencyMode:               o.LatencyMode,
		LatencyOffset:             maps.Clone(o.LatencyOffset),
		PeriodicProbe:             o.PeriodicProbe,
		EnableTime:                cloneEnableTime(o.EnableTime),
		EnableTimeZone:            o.EnableTimeZone,
	}
	if o.TopN != nil {
		runtime.TopN.Primary = o.TopN.Primary
	}
	if o.Hash != nil {
		runtime.Hash = LoadBalanceRuntimeHash{
			KeyParts:     slices.Clone(o.Hash.KeyParts),
			VirtualNodes: o.Hash.VirtualNodes,
			OnEmptyKey:   o.Hash.OnEmptyKey,
			KeySalt:      o.Hash.KeySalt,
		}
	}
	if runtime.Sorter == nil {
		runtime.Sorter = map[string]float64{}
	}
	if runtime.LatencyOffset == nil {
		runtime.LatencyOffset = map[string]int32{}
	}
	if runtime.EnableTime == nil {
		runtime.EnableTime = map[string][]string{}
	}
	if runtime.Hash.KeyParts == nil {
		runtime.Hash.KeyParts = []string{}
	}
	return runtime
}

// WithRuntimeOptions returns o with the options that can change replaced by
// runtime, keeping the members.
func (o LoadBalanceOutboundOptions) WithRuntimeOptions(runtime LoadBalanceRuntimeOptions) LoadBalanceOutboundOptions {
	options := LoadBalanceOutboundOptions{
		PrimaryOutbounds:          o.PrimaryOutbounds,
		BackupOutbounds:           o.BackupOutbounds,
		URL:                       runtime.URL,
		Interval:                  runtime.Interval,
		Timeout:                   runtime.Timeout,
		IdleTimeout:               runtime.IdleTimeout,
		Tolerance:                 runtime.Tolerance,
		TopN:                      &LoadBalanceTopNOptions{Primary: runtime.TopN.Primary},
		Strategy:                  runtime.Strategy,
		EmptyPoolAction:           runtime.EmptyPoolAction,
		InterruptExistConnections: runtime.InterruptExistConnections,
		PreferDomain:              runtime.PreferDomain,
		OverrideIP:                runtime.OverrideIP,
		LatencyMode:               runtime.LatencyMode,
		PeriodicProbe:             runtime.PeriodicProbe,
		EnableTimeZone:            runtime.EnableTimeZone,
	}
	if len(runtime.Sorter) > 0 {
		options.Sorter = runtime.Sorter
	}
	if len(runtime.LatencyOffset) > 0 {
		options.LatencyOffset = runtime.LatencyOffset
	}
	if len(runtime.EnableTime) > 0 {
		options.EnableTime = runtime.EnableTime
	}
	hash := LoadBalanceHashOptions(runtime.Hash)
	if len(hash.KeyParts) == 0 {
		hash.KeyParts = nil
	}
	if hash.KeyParts != nil || hash.VirtualNodes != 0 || hash.OnEmptyKey != "" || hash.KeySalt != "" {
		options.Hash = &hash
	}
	return options
}

func cloneEnableTime(enableTime map[string][]string) map[string][]string {
	if enableTime == nil {
		return nil
	}
	cloned := make(map[string][]string, len(enableTime))
	for tag, ranges := range enableTime {
		cloned[tag] = slices.Clone(ranges)
	}
	return cloned
}
