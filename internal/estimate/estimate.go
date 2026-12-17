// Package estimate turns a cluster snapshot plus usage history into a cost report: what the cluster costs today
// at list prices, what it would cost on each EU provider (UpCloud, Hetzner, OVHcloud, Scaleway) in three scenarios,
// and what to change to pay less anywhere.
package estimate

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/moveinfra/cloud-exit-cost-analyzer/internal/collect"
	"github.com/moveinfra/cloud-exit-cost-analyzer/internal/pricing"
	"github.com/moveinfra/cloud-exit-cost-analyzer/internal/usage"
)

// Options come from the Helm values.
type Options struct {
	Provider            string             // provider shown in detail: upcloud (default), hetzner, ovhcloud, scaleway
	Zone                string             // UpCloud zone to price, e.g. de-fra1
	MinNodes            int                // never plan fewer worker nodes than this (high availability)
	CPUHeadroom         float64            // right-sized CPU = p95 usage * (1 + CPUHeadroom)
	MemoryHeadroom      float64            // right-sized memory = max usage * (1 + MemoryHeadroom)
	NodeReserve         float64            // share of each server kept for the OS and kubelet (0.1 = 10%)
	InstancePrices      map[string]float64 // instance type -> price per hour, overrides list prices (GCP, DigitalOcean, discounts)
	CurrentDiscount     float64            // 0.2 = you pay 20% below list price (savings plans, EDP); applied to compute
	PriceSpotAsOnDemand bool               // count spot nodes at on-demand prices instead of leaving them out
	PlanFamilies        []string           // UpCloud plan families to use for nodes (general, HICPU, HIMEM, ...)
}

// DefaultOptions are the settings of an analyzer that was not configured. Build uses numbers as given: 0 means 0.
func DefaultOptions() Options {
	return Options{MinNodes: 3, CPUHeadroom: 0.25, MemoryHeadroom: 0.15, NodeReserve: 0.1}
}

func (o *Options) defaults() {
	if o.Provider == "" {
		o.Provider = "upcloud"
	}
	if o.Zone == "" {
		o.Zone = "de-fra1"
	}
	if len(o.PlanFamilies) == 0 {
		// Production plans. DEV and STARTER are hobby tiers, CLOUDNATIVE is billed by use.
		o.PlanFamilies = []string{"general", "HICPU", "HIMEM"}
	}
}

type Line struct {
	Item    string  `json:"item"`
	Detail  string  `json:"detail,omitempty"`
	Monthly float64 `json:"monthly"`
}

type Current struct {
	Provider string   `json:"provider"`
	Region   string   `json:"region"`
	Currency string   `json:"currency"`
	Lines    []Line   `json:"lines"`
	Total    float64  `json:"total"`
	TotalEUR float64  `json:"totalEUR"`
	Missing  []string `json:"missing"` // what could not be priced, so the total is a lower bound
}

type NodeGroup struct {
	Plan    string  `json:"plan"`
	Count   int     `json:"count"`
	Monthly float64 `json:"monthly"` // for all nodes in the group
}

type Scenario struct {
	ID          string      `json:"id"`
	Name        string      `json:"name"`
	Description string      `json:"description"`
	Nodes       []NodeGroup `json:"nodes"`
	Lines       []Line      `json:"lines"`
	TotalEUR    float64     `json:"totalEUR"`
	SavingsEUR  float64     `json:"savingsEUR"` // vs current, positive = cheaper on the target provider
	SavingsPct  float64     `json:"savingsPct"`
	Error       string      `json:"error,omitempty"`
}

type Recommendation struct {
	Kind       string  `json:"kind"`
	Target     string  `json:"target"`
	Detail     string  `json:"detail"`
	SavingsEUR float64 `json:"savingsEUR,omitempty"` // monthly, at the prices of the provider shown in detail
}

type WorkloadRow struct {
	collect.Workload
	UsageCPUP95Milli int64  `json:"usageCpuP95Milli"`
	UsageMemMaxBytes int64  `json:"usageMemoryMaxBytes"`
	Samples          uint32 `json:"samples"`
	SuggestCPUMilli  int64  `json:"suggestCpuMilli,omitempty"`
	SuggestMemBytes  int64  `json:"suggestMemoryBytes,omitempty"`
}

type Totals struct {
	Nodes, SpotNodes, ServerlessNodes int
	CPUMilli, MemoryBytes             int64 // node capacity
	ReqCPUMilli, ReqMemoryBytes       int64
	UseCPUMilli, UseMemoryBytes       int64 // sum of per-workload p95 CPU / max memory
	VolumeGB                          float64
	LoadBalancers                     int
}

// TargetEstimate is the three scenarios on one EU provider.
type TargetEstimate struct {
	Provider  string `json:"provider"`
	Name      string `json:"name"`
	Zone      string `json:"zone"`
	PriceDate string `json:"priceDate"`
	Primary   bool   `json:"primary"` // the provider shown in detail
	// ControlPlane says how Kubernetes is run there and what it costs per month, in words.
	ControlPlane string     `json:"controlPlane"`
	Scenarios    []Scenario `json:"scenarios"`
	Note         string     `json:"note,omitempty"`
	Error        string     `json:"error,omitempty"`
}

// Scenario returns the scenario with the given id, or nil.
func (t TargetEstimate) Scenario(id string) *Scenario {
	for i := range t.Scenarios {
		if t.Scenarios[i].ID == id && t.Scenarios[i].Error == "" {
			return &t.Scenarios[i]
		}
	}
	return nil
}

type Report struct {
	Generated       time.Time         `json:"generated"`
	Since           time.Time         `json:"usageSince"`
	Samples         int               `json:"usageSamples"`
	CoverageHours   float64           `json:"usageHours"`
	Provider        string            `json:"provider"`     // the provider shown in detail
	ProviderName    string            `json:"providerName"` //
	Zone            string            `json:"zone"`         // its zone or region
	UpCloudZone     string            `json:"upcloudZone"`  // the UpCloud zone used in the comparison
	Totals          Totals            `json:"totals"`
	Current         Current           `json:"current"`
	Scenarios       []Scenario        `json:"scenarios"` // of the provider shown in detail
	Targets         []TargetEstimate  `json:"targets"`   // every provider, cheapest first
	Recommendations []Recommendation  `json:"recommendations"`
	Workloads       []WorkloadRow     `json:"workloads"`
	Notes           []string          `json:"notes"`
	Warning         string            `json:"warning,omitempty"` // shown on top while usage data is thin
	PriceDates      map[string]string `json:"priceDates"`
}

const gib = 1 << 30

// Build computes the report.
func Build(snap *collect.Snapshot, store *usage.Store, book *pricing.Book, o Options) (*Report, error) {
	o.defaults()
	target := func(id string) (*pricing.Target, error) {
		if id == "upcloud" {
			return book.Target(id, o.Zone, o.PlanFamilies...)
		}
		return book.Target(id, "")
	}
	primary, err := target(o.Provider)
	if err != nil {
		return nil, err
	}
	first, last, samples := store.Coverage()
	r := &Report{Generated: time.Now().UTC(), Since: first, Samples: samples, CoverageHours: last.Sub(first).Hours(),
		Provider: primary.ID, ProviderName: primary.Name, Zone: primary.Zone, UpCloudZone: o.Zone,
		PriceDates: map[string]string{"fx": book.FX.Date}}

	rows, t := workloads(snap, store, o)
	r.Workloads = rows
	for _, n := range snap.Nodes {
		t.Nodes++
		if n.Spot {
			t.SpotNodes++
		}
		if n.Serverless {
			t.ServerlessNodes++
		}
		t.CPUMilli += n.CPUMilli
		t.MemoryBytes += n.MemoryBytes
	}
	for _, v := range snap.Volumes {
		t.VolumeGB += v.GB
	}
	t.LoadBalancers = len(snap.LoadBalancers)
	r.Totals = t

	r.Current = current(snap, book, o, &r.PriceDates)
	for _, id := range book.TargetIDs() {
		t, err := primary, error(nil)
		if id != primary.ID {
			t, err = target(id)
		}
		if err != nil { // a provider that cannot be priced is listed with the reason, it does not fail the report
			r.Targets = append(r.Targets, TargetEstimate{Provider: id, Name: id, Scenarios: []Scenario{}, Error: err.Error()})
			continue
		}
		te := TargetEstimate{Provider: t.ID, Name: t.Name, Zone: t.Zone, PriceDate: t.Generated, Primary: t.ID == primary.ID,
			Scenarios: scenarios(snap, rows, t, o), Note: t.Note, ControlPlane: controlPlaneText(t)}
		for i := range te.Scenarios {
			s := &te.Scenarios[i]
			if s.Error == "" && r.Current.TotalEUR > 0 {
				s.SavingsEUR = r.Current.TotalEUR - s.TotalEUR
				s.SavingsPct = 100 * s.SavingsEUR / r.Current.TotalEUR
			}
			if s.Nodes == nil { // empty lists, not null, for scripts reading the JSON
				s.Nodes = []NodeGroup{}
			}
			if s.Lines == nil {
				s.Lines = []Line{}
			}
		}
		if te.Primary {
			r.Scenarios = te.Scenarios
		}
		r.PriceDates[t.ID] = t.Generated
		r.Targets = append(r.Targets, te)
	}
	// cheapest first, by the scenario that needs no changes to the apps
	rank := func(t TargetEstimate) float64 {
		if s := t.Scenario("requests"); s != nil {
			return s.TotalEUR
		}
		return math.Inf(1)
	}
	sort.SliceStable(r.Targets, func(i, j int) bool { return rank(r.Targets[i]) < rank(r.Targets[j]) })
	r.Recommendations = recommendations(snap, rows, primary, r.Scenarios)
	r.Notes = notes(r, o, primary)
	if r.Current.Lines == nil {
		r.Current.Lines = []Line{}
	}
	if r.Recommendations == nil {
		r.Recommendations = []Recommendation{}
	}
	if r.Samples == 0 || r.CoverageHours < 24 {
		r.Warning = r.Notes[0]
	}
	return r, nil
}

func workloads(snap *collect.Snapshot, store *usage.Store, o Options) ([]WorkloadRow, Totals) {
	var t Totals
	rows := make([]WorkloadRow, 0, len(snap.Workloads))
	for _, w := range snap.Workloads {
		row := WorkloadRow{Workload: w}
		t.ReqCPUMilli += w.ReqCPUMilli
		t.ReqMemoryBytes += w.ReqMemory
		if st, ok := store.Stats(w.Key); ok {
			row.UsageCPUP95Milli, row.UsageMemMaxBytes, row.Samples = st.CPUP95Milli, st.MemMaxBytes, st.Samples
			t.UseCPUMilli += st.CPUP95Milli
			t.UseMemoryBytes += st.MemMaxBytes
			if st.Samples >= 60 && w.Pods > 0 {
				// per-pod suggestion, rounded up to 10m / 16Mi
				row.SuggestCPUMilli = roundUp(int64(float64(st.CPUP95Milli)*(1+o.CPUHeadroom))/int64(w.Pods), 10)
				row.SuggestCPUMilli = max(row.SuggestCPUMilli, 10)
				row.SuggestMemBytes = roundUp(int64(float64(st.MemMaxBytes)*(1+o.MemoryHeadroom))/int64(w.Pods), 16<<20)
			}
		} else {
			t.UseCPUMilli += w.ReqCPUMilli
			t.UseMemoryBytes += w.ReqMemory
		}
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool {
		return rows[i].ReqCPUMilli+rows[i].ReqMemory/(4<<20) > rows[j].ReqCPUMilli+rows[j].ReqMemory/(4<<20)
	})
	return rows, t
}

func current(snap *collect.Snapshot, book *pricing.Book, o Options, dates *map[string]string) Current {
	c := Current{Currency: "USD"}
	providers, regions := map[string]int{}, map[string]int{}
	for _, n := range snap.Nodes {
		providers[n.Provider]++
		regions[n.Region]++
	}
	c.Provider, c.Region = top(providers), top(regions)
	if c.Provider == "upcloud" {
		return currentUpCloud(snap, book, o, c)
	}
	cloud := book.Clouds[c.Provider]
	var region *pricing.Region
	if cloud != nil {
		region = cloud.Regions[c.Region]
		(*dates)[c.Provider] = cloud.Generated
		c.Currency = cloud.Currency
	}
	if region == nil {
		region = &pricing.Region{}
		if len(o.InstancePrices) == 0 {
			c.Missing = append(c.Missing, fmt.Sprintf("no built-in prices for %s %s: set instancePrices in the Helm values", or(c.Provider, "this provider"), c.Region))
		}
	}

	type group struct {
		count int
		price float64
	}
	groups := map[string]*group{}
	var unpriced, spot, serverless int
	for _, n := range snap.Nodes {
		switch {
		case n.Serverless:
			serverless++
			continue
		case n.Spot && !o.PriceSpotAsOnDemand:
			spot++
			continue
		}
		price, ok := o.InstancePrices[n.InstanceType]
		if !ok {
			price, ok = region.Instances[n.InstanceType]
		}
		if !ok {
			unpriced++
			continue
		}
		g := groups[n.InstanceType]
		if g == nil {
			g = &group{price: price}
			groups[n.InstanceType] = g
		}
		g.count++
	}
	names := make([]string, 0, len(groups))
	for k := range groups {
		names = append(names, k)
	}
	sort.Strings(names)
	discount := 1 - o.CurrentDiscount
	for _, k := range names {
		g := groups[k]
		c.Lines = append(c.Lines, Line{Item: fmt.Sprintf("%d × %s", g.count, k),
			Detail: fmt.Sprintf("%.4f/h list", g.price), Monthly: float64(g.count) * g.price * pricing.HoursPerMonth * discount})
	}
	if o.CurrentDiscount > 0 {
		c.Lines = append(c.Lines, Line{Item: "Discount on compute", Detail: fmt.Sprintf("%.0f%% below list, from your settings", 100*o.CurrentDiscount)})
	}
	if region.ControlPlaneHourly > 0 {
		c.Lines = append(c.Lines, Line{Item: "Kubernetes control plane", Detail: fmt.Sprintf("%.2f/h", region.ControlPlaneHourly), Monthly: region.ControlPlaneHourly * pricing.HoursPerMonth})
	}

	var gb float64
	byType := map[string]float64{}
	var unknownGB float64
	for _, v := range snap.Volumes {
		if p, ok := region.StorageGBMonth[v.Type]; ok {
			byType[v.Type] += v.GB
			gb += v.GB * p
		} else {
			unknownGB += v.GB
		}
	}
	if gb > 0 {
		parts := []string{}
		for k, v := range byType {
			parts = append(parts, fmt.Sprintf("%.0f GB %s", v, k))
		}
		sort.Strings(parts)
		c.Lines = append(c.Lines, Line{Item: "Persistent volumes", Detail: strings.Join(parts, ", "), Monthly: gb})
	}
	if n := len(snap.LoadBalancers); n > 0 && region.LoadBalancerHourly > 0 {
		c.Lines = append(c.Lines, Line{Item: fmt.Sprintf("%d × load balancer", n), Detail: "hourly part only, traffic (LCU) not included",
			Monthly: float64(n) * region.LoadBalancerHourly * pricing.HoursPerMonth})
	} else if n > 0 {
		c.Missing = append(c.Missing, fmt.Sprintf("%d load balancer(s)", n))
	}
	if unpriced > 0 {
		c.Missing = append(c.Missing, fmt.Sprintf("%d node(s) with an instance type not in the price list", unpriced))
	}
	if spot > 0 {
		c.Missing = append(c.Missing, fmt.Sprintf("%d spot node(s): spot prices change hourly (set priceSpotAsOnDemand to count them)", spot))
	}
	if serverless > 0 {
		c.Missing = append(c.Missing, fmt.Sprintf("%d serverless node(s) (Fargate / virtual nodes)", serverless))
	}
	if unknownGB > 0 {
		c.Missing = append(c.Missing, fmt.Sprintf("%.0f GB of volumes of an unpriced type", unknownGB))
	}
	c.Missing = append(c.Missing, "data transfer (egress), backups, snapshots, NAT gateways and other services outside Kubernetes")

	for _, l := range c.Lines {
		c.Total += l.Monthly
	}
	if eur, ok := book.FX.ToEUR(c.Total, c.Currency); ok {
		c.TotalEUR = eur
	}
	return c
}

// currentUpCloud prices a cluster that already runs on UpCloud. Nodes carry no plan label, so each is priced as the
// cheapest plan of the configured families with the same vCPU and memory; the report says so.
func currentUpCloud(snap *collect.Snapshot, book *pricing.Book, o Options, c Current) Current {
	c.Currency = "EUR"
	z, err := book.UpCloud.Zone(c.Region, o.PlanFamilies...)
	if err != nil {
		c.Missing = append(c.Missing, err.Error())
		return c
	}
	counts, price := map[string]int{}, map[string]float64{}
	for _, n := range snap.Nodes {
		p, ok := fit(z.Plans, n.CPUMilli, n.MemoryBytes)
		if !ok {
			c.Missing = append(c.Missing, "node "+n.Name+": no plan of this size")
			continue
		}
		counts[p.Name]++
		price[p.Name] = p.Monthly
	}
	names := make([]string, 0, len(counts))
	for k := range counts {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		c.Lines = append(c.Lines, Line{Item: fmt.Sprintf("%d × %s", counts[k], k), Detail: "plan matched by vCPU and memory", Monthly: float64(counts[k]) * price[k]})
	}
	if z.ControlPlaneMonthly > 0 {
		c.Lines = append(c.Lines, Line{Item: "Managed Kubernetes control plane", Detail: "production plan assumed", Monthly: z.ControlPlaneMonthly})
	}
	var gb, cost float64
	for _, v := range snap.Volumes {
		p := z.StorageMaxIOPSMonth
		if v.Type == "standard" && z.StorageStandardMonth > 0 {
			p = z.StorageStandardMonth
		}
		gb += v.GB
		cost += v.GB * p
	}
	if gb > 0 {
		c.Lines = append(c.Lines, Line{Item: "Block storage", Detail: fmt.Sprintf("%.0f GB", gb), Monthly: cost})
	}
	if n := len(snap.LoadBalancers); n > 0 {
		c.Lines = append(c.Lines, Line{Item: fmt.Sprintf("%d × managed load balancer", n), Monthly: float64(n) * z.LoadBalancerMonthly})
	}
	c.Missing = append(c.Missing, "data transfer, backups and other services outside Kubernetes")
	for _, l := range c.Lines {
		c.Total += l.Monthly
	}
	c.TotalEUR = c.Total
	return c
}

// demand is what has to fit on the new nodes.
type demand struct {
	cpu, mem       int64 // non-DaemonSet total
	dsCPU, dsMem   int64 // DaemonSet per node
	maxCPU, maxMem int64 // largest single pod
}

func scenarios(snap *collect.Snapshot, rows []WorkloadRow, z *pricing.Target, o Options) []Scenario {
	var boundGB, allGB float64
	for _, v := range snap.Volumes {
		allGB += v.GB
		if v.Phase == "Bound" {
			boundGB += v.GB
		}
	}
	shared := func(gb float64, lbs int) []Line {
		lines := []Line{}
		if z.ControlPlaneMonthly > 0 {
			lines = append(lines, Line{Item: "Managed Kubernetes control plane", Detail: productDetail(z, z.ControlPlaneProduct), Monthly: z.ControlPlaneMonthly})
		} else if p, ok := controlPlanePlan(z); ok && z.SelfManaged {
			lines = append(lines, Line{Item: fmt.Sprintf("%d × %s control plane servers", controlPlaneNodes, p.Name),
				Detail: z.Name + " has no managed Kubernetes: you run the control plane yourself", Monthly: controlPlaneNodes * p.Monthly})
		}
		if gb > 0 {
			lines = append(lines, Line{Item: fmt.Sprintf("Block storage (%s)", z.StorageProduct), Detail: fmt.Sprintf("%.0f GB", gb), Monthly: gb * z.StorageGBMonth})
		}
		if lbs > 0 && z.LoadBalancerMonthly > 0 {
			lines = append(lines, Line{Item: fmt.Sprintf("%d × managed load balancer", lbs), Detail: productDetail(z, z.LoadBalancerProduct), Monthly: float64(lbs) * z.LoadBalancerMonthly})
		}
		return lines
	}
	lbs := len(snap.LoadBalancers)

	// 1. Same servers: each node gets the cheapest plan at least as big.
	same := Scenario{ID: "same", Name: "Same servers", Description: "Each node replaced by the closest " + z.Name + " plan with at least the same vCPU and memory. No changes to your apps."}
	counts := map[string]int{}
	price := map[string]float64{}
	for _, n := range snap.Nodes {
		if n.Serverless {
			continue
		}
		p, ok := fit(z.Plans, n.CPUMilli, n.MemoryBytes)
		if !ok {
			same.Error = fmt.Sprintf("no %s plan as large as node %s", z.Name, n.Name)
			break
		}
		counts[p.Name]++
		price[p.Name] = p.Monthly
	}
	for name, c := range counts {
		same.Nodes = append(same.Nodes, NodeGroup{Plan: name, Count: c, Monthly: float64(c) * price[name]})
	}
	sort.Slice(same.Nodes, func(i, j int) bool { return same.Nodes[i].Monthly > same.Nodes[j].Monthly })
	same.Lines = shared(allGB, lbs)
	finish(&same)

	// 2. Same requests, packed onto the cheapest set of equal nodes.
	var req, use demand
	for _, w := range rows {
		cpu, mem := w.ReqCPUMilli, w.ReqMemory
		ucpu, umem := cpu, mem
		if w.Samples >= 60 {
			ucpu = w.SuggestCPUMilli * int64(w.Pods)
			umem = w.SuggestMemBytes * int64(w.Pods)
		}
		if w.Kind == "DaemonSet" {
			per := int64(max(w.Pods, 1))
			req.dsCPU, req.dsMem = req.dsCPU+cpu/per, req.dsMem+mem/per
			use.dsCPU, use.dsMem = use.dsCPU+ucpu/per, use.dsMem+umem/per
			continue
		}
		req.cpu, req.mem = req.cpu+cpu, req.mem+mem
		use.cpu, use.mem = use.cpu+ucpu, use.mem+umem
		req.maxCPU, req.maxMem = max(req.maxCPU, w.MaxPodCPU), max(req.maxMem, w.MaxPodMem)
		if w.Pods > 0 {
			use.maxCPU, use.maxMem = max(use.maxCPU, ucpu/int64(w.Pods)), max(use.maxMem, umem/int64(w.Pods))
		}
	}
	packed := pack(Scenario{ID: "requests", Name: "Current requests",
		Description: "Your pods' current CPU and memory requests, packed onto the cheapest set of " + z.Name + " servers. No changes to your apps."}, req, z, o)
	packed.Lines = append(packed.Lines, shared(boundGB, lbs)...)
	finish(&packed)

	right := pack(Scenario{ID: "rightsized", Name: "Right-sized",
		Description: fmt.Sprintf("Requests lowered to measured usage (p95 CPU +%.0f%%, peak memory +%.0f%%), one load balancer with an ingress controller, unused volumes removed.", 100*o.CPUHeadroom, 100*o.MemoryHeadroom)}, use, z, o)
	right.Lines = append(right.Lines, shared(boundGB, min(lbs, 1))...)
	finish(&right)
	return []Scenario{same, packed, right}
}

// pack picks the plan whose cheapest node count fits the demand, keeping NodeReserve of each node free.
func pack(s Scenario, d demand, z *pricing.Target, o Options) Scenario {
	best, bestCost, bestN := pricing.Plan{}, math.Inf(1), 0
	for _, p := range z.Plans {
		allocCPU := int64(float64(p.Cores*1000)*(1-o.NodeReserve)) - d.dsCPU
		allocMem := int64(float64(int64(p.MemoryMiB)<<20)*(1-o.NodeReserve)) - d.dsMem
		if allocCPU <= 0 || allocMem <= 0 || d.maxCPU > allocCPU || d.maxMem > allocMem {
			continue
		}
		n := max(o.MinNodes, ceilDiv(d.cpu, allocCPU), ceilDiv(d.mem, allocMem))
		if n > 500 {
			continue
		}
		cost := float64(n) * p.Monthly
		if cost < bestCost || (cost == bestCost && n < bestN) {
			best, bestCost, bestN = p, cost, n
		}
	}
	if bestN == 0 {
		s.Error = "no " + z.Name + " plan fits the largest pod"
		return s
	}
	s.Nodes = []NodeGroup{{Plan: best.Name, Count: bestN, Monthly: bestCost}}
	return s
}

func finish(s *Scenario) {
	for _, n := range s.Nodes {
		s.TotalEUR += n.Monthly
	}
	for _, l := range s.Lines {
		s.TotalEUR += l.Monthly
	}
}

func fit(plans []pricing.Plan, cpuMilli, memBytes int64) (pricing.Plan, bool) {
	for _, p := range plans { // cheapest first
		// Cloud instances report slightly less memory than their nominal size; allow 5%.
		if int64(p.Cores)*1000 >= cpuMilli && float64(int64(p.MemoryMiB)<<20) >= float64(memBytes)*0.95 {
			return p, true
		}
	}
	return pricing.Plan{}, false
}

func recommendations(snap *collect.Snapshot, rows []WorkloadRow, z *pricing.Target, sc []Scenario) []Recommendation {
	var out []Recommendation
	cpuEUR, memEUR := unitPrices(z)
	for _, w := range rows {
		if w.Samples < 60 || w.Pods == 0 {
			continue
		}
		perCPU, perMem := w.ReqCPUMilli/int64(w.Pods), w.ReqMemory/int64(w.Pods)
		switch {
		case perMem > 0 && w.UsageMemMaxBytes/int64(w.Pods) > perMem:
			out = append(out, Recommendation{Kind: "Raise memory request", Target: w.Key,
				Detail: fmt.Sprintf("uses up to %s per pod but requests %s: pods can be evicted or crowd out others. Set requests.memory: %s.",
					mib(w.UsageMemMaxBytes/int64(w.Pods)), mib(perMem), mib(w.SuggestMemBytes))})
		case perCPU == 0 && perMem == 0:
			out = append(out, Recommendation{Kind: "Set requests", Target: w.Key,
				Detail: fmt.Sprintf("no requests, so the scheduler cannot plan for it. Suggested: cpu %dm, memory %s.", w.SuggestCPUMilli, mib(w.SuggestMemBytes))})
		default:
			saveCPU := max(perCPU-w.SuggestCPUMilli, 0) * int64(w.Pods)
			saveMem := max(perMem-w.SuggestMemBytes, 0) * int64(w.Pods)
			if saveCPU >= 200 || saveMem >= 512<<20 {
				eur := float64(saveCPU)/1000*cpuEUR + float64(saveMem)/gib*memEUR
				out = append(out, Recommendation{Kind: "Lower requests", Target: w.Key, SavingsEUR: eur,
					Detail: fmt.Sprintf("requests cpu %dm / memory %s per pod, uses p95 %dm / peak %s. Set cpu %dm, memory %s.",
						perCPU, mib(perMem), w.UsageCPUP95Milli/int64(w.Pods), mib(w.UsageMemMaxBytes/int64(w.Pods)), w.SuggestCPUMilli, mib(w.SuggestMemBytes))})
			}
		}
	}
	var loose float64
	var names []string
	for _, v := range snap.Volumes {
		if v.Phase != "Bound" {
			loose += v.GB
			names = append(names, v.Name)
		}
	}
	if loose > 0 {
		out = append(out, Recommendation{Kind: "Delete unused volumes", Target: strings.Join(names, ", "), SavingsEUR: loose * z.StorageGBMonth,
			Detail: fmt.Sprintf("%.0f GB in volumes no claim uses (Released or Available). Back up, then delete.", loose)})
	}
	if n := len(snap.LoadBalancers); n > 1 {
		out = append(out, Recommendation{Kind: "Share one load balancer", Target: strings.Join(snap.LoadBalancers, ", "), SavingsEUR: float64(n-1) * z.LoadBalancerMonthly,
			Detail: fmt.Sprintf("%d Services of type LoadBalancer. Route HTTP(S) through one ingress controller instead.", n)})
	}
	if len(sc) == 3 && sc[1].Error == "" && sc[2].Error == "" && sc[1].TotalEUR-sc[2].TotalEUR > 1 {
		from, to := sc[1].Nodes[0], sc[2].Nodes[0]
		detail := fmt.Sprintf("with the request changes above the cluster needs %d × %s instead of %d × %s", to.Count, to.Plan, from.Count, from.Plan)
		if len(snap.LoadBalancers) > 1 {
			detail += ", plus one shared load balancer"
		}
		out = append(out, Recommendation{Kind: "Right-size the cluster", Target: "all workloads", SavingsEUR: sc[1].TotalEUR - sc[2].TotalEUR, Detail: detail + "."})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].SavingsEUR > out[j].SavingsEUR })
	return out
}

// unitPrices estimates EUR per vCPU-month and per GiB-month from the plan list (cheapest plan with 4 GiB per vCPU).
func unitPrices(z *pricing.Target) (cpu, mem float64) {
	for _, p := range z.Plans {
		if p.Cores >= 2 && p.MemoryMiB == p.Cores*4096 {
			// split the price evenly between CPU and memory
			return p.Monthly / 2 / float64(p.Cores), p.Monthly / 2 / (float64(p.MemoryMiB) / 1024)
		}
	}
	return 0, 0
}

func notes(r *Report, o Options, t *pricing.Target) []string {
	var n []string
	switch h := r.CoverageHours; {
	case r.Samples == 0:
		n = append(n, "No usage data yet (metrics-server not reachable or just started). Right-sized numbers use requests until usage comes in.")
	case h < 24:
		n = append(n, fmt.Sprintf("Usage collected for %.1f hours. Leave the analyzer running for at least 7 days to cover weekly peaks before acting on right-sizing.", h))
	case h < 24*7:
		n = append(n, fmt.Sprintf("Usage collected for %.1f days. A full week covers weekly peaks.", h/24))
	}
	n = append(n, fmt.Sprintf("%s %s, list prices in EUR excluding VAT. Current costs are list prices converted to EUR with the ECB rate of %s.", t.Name, t.Zone, r.PriceDates["fx"]))
	if t.SelfManaged {
		n = append(n, fmt.Sprintf("%s has no managed Kubernetes. The estimate adds %d small servers for a control plane you run yourself (for example with k3s, Talos or kubeadm); the work of running it is not priced.", t.Name, controlPlaneNodes))
	}
	if t.Note != "" {
		n = append(n, t.Name+" prices: "+t.Note)
	}
	if len(r.Targets) > 1 {
		n = append(n, "The provider table compares dedicated-CPU server plans, each provider's production Kubernetes control plane, its standard SSD block storage and its smallest production load balancer. Products differ in performance and limits: check the ones that matter to you.")
	}
	if r.Current.Provider == "upcloud" {
		n = append(n, "This cluster already runs on UpCloud: today's cost is estimated from node sizes, and the scenarios show what right-sizing saves.")
	}
	if r.Current.Provider == "azure" {
		n = append(n, "Azure: control plane counted at the AKS Standard tier. Clusters on the Free tier pay no control plane fee.")
	}
	if o.MinNodes > 0 {
		n = append(n, fmt.Sprintf("Packed scenarios keep at least %d nodes and %.0f%% of each node free for the system.", o.MinNodes, 100*o.NodeReserve))
	}
	return n
}

// controlPlaneNodes is the size of a self-managed, highly available control plane.
const controlPlaneNodes = 3

// controlPlanePlan is the cheapest server with at least 2 vCPU and 4 GiB, of any family.
func controlPlanePlan(z *pricing.Target) (pricing.Plan, bool) {
	for _, p := range z.All { // cheapest first
		if p.Cores >= 2 && p.MemoryMiB >= 4096 {
			return p, true
		}
	}
	return pricing.Plan{}, false
}

func controlPlaneText(z *pricing.Target) string {
	if z.ControlPlaneMonthly > 0 {
		return fmt.Sprintf("managed (%s), €%.0f", z.ControlPlaneProduct, z.ControlPlaneMonthly)
	}
	if p, ok := controlPlanePlan(z); ok && z.SelfManaged {
		return fmt.Sprintf("self-managed, %d × %s, €%.0f", controlPlaneNodes, p.Name, controlPlaneNodes*p.Monthly)
	}
	return "not priced"
}

// productDetail names the provider's product in the comparison rows; UpCloud lines stay as short as before.
func productDetail(z *pricing.Target, product string) string {
	if z.ID == "upcloud" {
		return ""
	}
	return product
}

func ceilDiv(a, b int64) int {
	if a <= 0 {
		return 0
	}
	return int((a + b - 1) / b)
}

func roundUp(v, step int64) int64 { return (v + step - 1) / step * step }

func mib(b int64) string {
	if b >= gib && b%(gib/4) == 0 {
		return strconv.FormatFloat(float64(b)/gib, 'f', -1, 64) + "Gi"
	}
	return fmt.Sprintf("%dMi", b>>20)
}

func top(m map[string]int) string {
	best, n := "", -1
	for k, v := range m {
		if v > n || (v == n && k < best) {
			best, n = k, v
		}
	}
	return best
}

func or(s, def string) string {
	if s == "" {
		return def
	}
	return s
}
