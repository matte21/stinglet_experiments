package main

import (
	"context"
	"database/sql"
	"encoding/csv"
	"fmt"
	"io"
	"log"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/go-logr/logr"
	cadvisorapi "github.com/google/cadvisor/info/v1"
	v1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/informers"
	clientsetfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/events"
	"k8s.io/klog/v2"
	"k8s.io/kubernetes/pkg/scheduler"
	schedcfg "k8s.io/kubernetes/pkg/scheduler/apis/config"
	"k8s.io/kubernetes/pkg/scheduler/profile"
	_ "modernc.org/sqlite"
)

var Version = "dev"

type hostAgent interface {
	Admit(*v1.Pod) (string, error)
	HandleDeparture(podName string) error
}

// Note: currently we assume that SMT is enabled with two threads per core.
const (
	threadsPerCore   = 2
	reservedCPUs     = threadsPerCore
	reservedMemBytes = 1 << 12
	// The following values are taken from S4.
	intraNUMADistance    = 10
	intraSocketDistance  = 12
	outOfSocketDistance  = 21
	zNUMADistancePenalty = 4

	miniDefaultK8sScheduler = "mini-default-k8s-sched"

	farMemK8sSchedResource = "mol.gatech/far-mem"

	eventsBufferLength = 5
)

var midToLoggingPeriod = map[int]int64{
	1:  50000,
	4:  1100,
	6:  50000,
	10: 320,
	11: 50000,
	16: 50000,
	19: 4460,
	21: 50000,
	27: 50000,
	34: 50000,
}

func main() {
	klog.SetOutput(io.Discard)
	klog.SetLogger(logr.Discard())

	log.Printf("SIM: Running %s\n", Version)

	parseFlagsOrDie()

	cfg := parseCfgOrDie(*cfgFile)

	db, closeConnFunc := connectToTraceDBOrDie(*traceDBFile, len(cfg.Traces))
	defer closeConnFunc()

	// TODO: a single ctx/cancel fot all workers is too coarse-grained, we need to switch to
	// per-machineID contexts.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var leftoversMux sync.Mutex
	workItems, workLeftovers := prepareWorkOrDie(ctx, db, cfg, *numWorkers)

	// Now, actually start the workers.
	var wg sync.WaitGroup
	wg.Add(*numWorkers)
	for i := 0; i < *numWorkers; i++ {
		go func(j int) {
			defer wg.Done()

			for {
				worker(ctx, cancel, workItems[j])

				// If there are work leftovers, complete one.
				leftoversMux.Lock()
				if len(workLeftovers) > 0 {
					for j = range workLeftovers {
						break
					}
					delete(workLeftovers, j)
					leftoversMux.Unlock()
					continue
				}
				leftoversMux.Unlock()
				return
			}
		}(i)
	}

	wg.Wait()

	printResultsOrDie(workItems)
}

// TODO: make this perversely inefficient function more efficient.
func printResultsOrDie(workItems []work) {
	for _, w := range workItems {
		for _, c := range w.clusters {
			fileName := fmt.Sprintf("%s/%s-%d-%s-%s.csv", *outputDir, *outputFilePrefix, w.machineID, c.schedAlgo, c.hostType)

			f, err := os.OpenFile(fileName, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
			if err != nil {
				log.Fatalf("failed to open results file %s: %v\n", fileName, err)
			}

			var invariantsFileName string
			var invF *os.File
			if c.agentName == "stinglet" {
				invariantsFileName = fmt.Sprintf("%s/%s-%d-%s-%s-invariants.txt", *outputDir, *outputFilePrefix, w.machineID, c.schedAlgo, c.hostType)
				invF, err = os.OpenFile(invariantsFileName, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
				if err != nil {
					log.Fatalf("failed to open invariants file %s: %v\n", invariantsFileName, err)
				}
			}

			func() {
				defer func() {
					if err := f.Close(); err != nil {
						log.Printf("failed to close results file %s: %v\n", fileName, err)
					}
					if c.agentName == "stinglet" {
						if err := invF.Close(); err != nil {
							log.Printf("failed to close invariants file %s: %v\n", invariantsFileName, err)
						}
					}
				}()

				info, err := f.Stat()
				if err != nil {
					log.Fatalf("failed to stat results file %s: %v\n", fileName, err)
				}

				wtr := csv.NewWriter(f)

				if info.Size() == 0 {
					if err := wtr.Write([]string{
						"agent",
						"arrivalsCount",
						"schedulerRejectsCount",
						"agentRejectsCount",
						"agentRejectsHostsWorthOfMem",
						"avgHostsWorthOfMemUtil",
						"avgHostsWorthOfCPUUtil",
						"admitTimeAvgUsec",
						"schedTimeAvgUsec",
						"schedRejectAvgMemRatio",
						"agentRejectAvgMemRatio",
					}); err != nil {
						log.Fatalf("failed to write summary header to %s: %v\n", fileName, err)
					}
				}

				if err := wtr.Write([]string{
					c.agentName,
					strconv.FormatUint(c.arrivalsCount, 10),
					strconv.FormatUint(c.schedulerRejectsCount, 10),
					strconv.FormatUint(c.agentRejectsCount, 10),
					strconv.FormatFloat(c.agentRejectsHostsWorthOfMem, 'f', -1, 64),
					strconv.FormatFloat(c.avgHostsWorthOfMemUtil, 'f', -1, 64),
					strconv.FormatFloat(c.avgHostsWorthOfCPUUtil, 'f', -1, 64),
					strconv.FormatFloat(c.admitTimeAvgUsec, 'f', -1, 64),
					strconv.FormatFloat(c.schedTimeAvgUsec, 'f', -1, 64),
					strconv.FormatFloat(c.schedRejectAvgMemRatio, 'f', -1, 64),
					strconv.FormatFloat(c.agentRejectAvgMemRatio, 'f', -1, 64),
				}); err != nil {
					log.Fatalf("failed to write summary row to %s: %v\n", fileName, err)
				}

				wtr.Flush()
				if err := wtr.Error(); err != nil {
					log.Fatalf("failed to flush summary csv writer for %s: %v\n", fileName, err)
				}

				// invariants file.
				if c.agentName == "stinglet" {
					fmt.Fprintf(invF, "cxl_trunc: %d\nnormal_trunc: %d\njoint_trunc: %d\n",
						c.cxlMemTruncCount, c.normalMemTruncCount, c.jointTruncCount)
				}
			}()
		}
	}

	for _, w := range workItems {
		for _, c := range w.clusters {
			fileName := fmt.Sprintf("%s/%s-%d-%s-%s.csv", *outputDir, *outputFilePrefix, w.machineID, c.schedAlgo, c.hostType)

			f, err := os.OpenFile(fileName, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
			if err != nil {
				log.Fatalf("failed to reopen results file %s: %v\n", fileName, err)
			}

			func() {
				defer func() {
					if err := f.Close(); err != nil {
						log.Printf("failed to close results file %s: %v\n", fileName, err)
					}
				}()

				wtr := csv.NewWriter(f)

				if err := wtr.Write([]string{}); err != nil {
					log.Fatalf("failed to write blank row to %s: %v\n", fileName, err)
				}

				if err := wtr.Write([]string{c.agentName, ""}); err != nil {
					log.Fatalf("failed to write agent section header to %s: %v\n", fileName, err)
				}

				if err := wtr.Write([]string{"reject_reason", "count"}); err != nil {
					log.Fatalf("failed to write reject-reason header to %s: %v\n", fileName, err)
				}

				rejectReasons := make([]string, 0, len(c.agentRejectReasonToCount))
				for reason := range c.agentRejectReasonToCount {
					rejectReasons = append(rejectReasons, reason)
				}
				sort.Strings(rejectReasons)

				for _, reason := range rejectReasons {
					if err := wtr.Write([]string{
						reason,
						strconv.FormatUint(c.agentRejectReasonToCount[reason], 10),
					}); err != nil {
						log.Fatalf("failed to write reject-reason row to %s: %v\n", fileName, err)
					}
				}

				wtr.Flush()
				if err := wtr.Error(); err != nil {
					log.Fatalf("failed to flush reject-reason csv writer for %s: %v\n", fileName, err)
				}
			}()
		}
	}

	for _, w := range workItems {
		for _, c := range w.clusters {
			fileName := fmt.Sprintf("%s/%s-%d-%s-%s-%s-util-samples.csv",
				*outputDir, *outputFilePrefix, w.machineID, c.schedAlgo, c.hostType, c.agentName)

			f, err := os.OpenFile(fileName, os.O_CREATE|os.O_WRONLY, 0o644)
			if err != nil {
				log.Fatalf("failed to open util samples file %s: %v\n", fileName, err)
			}

			func() {
				defer func() {
					if err := f.Close(); err != nil {
						log.Printf("failed to close util samples file %s: %v\n", fileName, err)
					}
				}()

				wtr := csv.NewWriter(f)

				if err := wtr.Write([]string{c.agentName}); err != nil {
					log.Fatalf("failed to write util samples header to %s: %v\n", fileName, err)
				}

				for _, s := range c.curHostsWorthOfMemUtilSamples {
					if err := wtr.Write([]string{strconv.FormatFloat(s, 'f', -1, 64)}); err != nil {
						log.Fatalf("failed to write util sample to %s: %v\n", fileName, err)
					}
				}

				wtr.Flush()
				if err := wtr.Error(); err != nil {
					log.Fatalf("failed to flush util samples csv writer for %s: %v\n", fileName, err)
				}
			}()
		}
	}
}

func connectToTraceDBOrDie(dbFile string, numConns int) (*sql.DB, func()) {
	db, err := sql.Open("sqlite", "file:"+dbFile+"?mode=ro")
	if err != nil {
		log.Fatalf("SIM: Fatal: failed to open sqlite DB file %s storing the trace: %v", dbFile, err)
	}

	db.SetMaxOpenConns(numConns)
	db.SetMaxIdleConns(numConns)

	closeDB := func() {
		if err := db.Close(); err != nil {
			log.Printf("SIM: Failed to close sqlite DB file %s storing the trace: %v\n", dbFile, err)
		}
	}

	return db, closeDB
}

// TODO: this function assumes that numWorkers <= num of effective work items. If the assumption
// isn't met it's buggy. But it should be easy to fix that: at some point, do that.
func prepareWorkOrDie(ctx context.Context, db *sql.DB, cfg *Cfg, numWorkers int) ([]work, map[int]struct{}) {
	numWorkItems := numWorkers
	if numWorkers < len(cfg.Traces) {
		numWorkItems = len(cfg.Traces)
	}
	workItems := make([]work, len(cfg.Traces), numWorkItems)

	for i, t := range cfg.Traces {
		w := work{
			machineID:          t.MachineID,
			logginPeriodEvents: midToLoggingPeriod[t.MachineID],
			db:                 db,
		}

		workItemIsBothReaderAndProcessor := i >= numWorkers-len(cfg.Traces)
		if workItemIsBothReaderAndProcessor {
			// If we're here readers of trace events are also processors of events.
			numClusters := len(t.Specs) * len(cfg.Agents) * len(cfg.HostResources)
			w.clusters = make([]*cluster, numClusters)

			for specI, spec := range t.Specs {
				for agentI, agent := range cfg.Agents {
					for hostResI, hostResources := range cfg.HostResources {
						clusterIdx := agentI*len(t.Specs)*len(cfg.HostResources) + specI*len(cfg.HostResources) + hostResI
						w.clusters[clusterIdx] = newClusterOrDie(ctx, spec.SchedulingAlgo, agent, spec.NumHosts, hostResources, t.CXLMemPercent)
					}
				}
			}
		}

		workItems[i] = w
	}

	for i := len(cfg.Traces); i < numWorkers; i++ {
		// get the index of the trace this this worker must process.
		traceIdx := i % len(cfg.Traces)

		work, processorEventsChan := newWorkForProcessor(ctx, cfg, traceIdx, numWorkers, i)
		workItems = append(workItems, work)

		// wire the out channel for the corresponding reader.
		workItems[traceIdx].outChans = append(workItems[traceIdx].outChans, processorEventsChan)
	}

	workLeftovers := make(map[int]struct{})
	for i := numWorkers; i < len(cfg.Traces); i++ {
		workLeftovers[i] = struct{}{}
	}

	return workItems, workLeftovers
}

// newWorkForProcessor returns the work item for a processor-only worker, and the send side of the
// channel that the work item receives trace events from (to be wired to the trace's reader).
func newWorkForProcessor(ctx context.Context, cfg *Cfg, traceIdx, numWorkers, workerIdx int) (work, chan<- traceEvent) {
	trace := cfg.Traces[traceIdx]
	startClusterIdx, endClusterIdx := clusterIndicesForProcessor(cfg, numWorkers, workerIdx)
	clusters := newClustersForProcessorOrDie(ctx, cfg, trace, startClusterIdx, endClusterIdx)
	ch := make(chan traceEvent, eventsBufferLength)
	w := work{
		machineID:          trace.MachineID,
		logginPeriodEvents: midToLoggingPeriod[trace.MachineID],
		inChan:             ch,
		clusters:           clusters,
	}
	return w, ch
}

// clusterIndicesForProcessor returns the range [startClusterIdx, endClusterIdx) of the indices of
// the clusters that the processor-only work item with index workItemIdx must process.
// workItemIdx must be >= len(cfg.Traces): the work items before that are the trace readers.
//
// Processors are assigned to traces round-robin, and the clusters of a trace are split as evenly
// as possible among the processors of that trace.
func clusterIndicesForProcessor(cfg *Cfg, numWorkers, workItemIdx int) (startClusterIdx, endClusterIdx int) {
	traceIdx := workItemIdx % len(cfg.Traces)
	trace := cfg.Traces[traceIdx]

	// Minimum number of workers that are only processors for each cfg trace AKA machine ID.
	minNumProcessorsOnly := (numWorkers / len(cfg.Traces)) - 1

	// All trace indices < the following one have one more processor on top of minNumProcessorsOnly.
	minTraceIdxWOExtraProcessor := numWorkers % len(cfg.Traces)

	numProcessorsForThisTrace := minNumProcessorsOnly
	if traceIdx < minTraceIdxWOExtraProcessor {
		numProcessorsForThisTrace++
	}

	totNumClusters := len(trace.Specs) * len(cfg.Agents) * len(cfg.HostResources)

	// Now, determine how many clusters this processor must process.
	procIdx := workItemIdx / len(cfg.Traces)

	numClustersForThisProcessor := totNumClusters / numProcessorsForThisTrace
	maxProcIdxWExcessCluster := totNumClusters % numProcessorsForThisTrace
	if procIdx <= maxProcIdxWExcessCluster {
		numClustersForThisProcessor++
	}
	startClusterIdx = (procIdx - 1) * numClustersForThisProcessor
	if procIdx > maxProcIdxWExcessCluster {
		startClusterIdx += maxProcIdxWExcessCluster
	}
	endClusterIdx = startClusterIdx + numClustersForThisProcessor

	return startClusterIdx, endClusterIdx
}

// newClustersForProcessorOrDie creates the clusters of `trace` whose index is in
// [startClusterIdx, endClusterIdx). A cluster's index is determined by its agent, spec and host
// resources: agentI*numSpecs*numHostResources + specI*numHostResources + hostResI. The cluster
// with index i is at position i-startClusterIdx in the returned slice.
func newClustersForProcessorOrDie(ctx context.Context, cfg *Cfg, trace *traceCfg, startClusterIdx, endClusterIdx int) []*cluster {
	clusters := make([]*cluster, endClusterIdx-startClusterIdx)

	// This loop is inefficient, since it re-runs, identical, for multiple invocations of this
	// function, and each invocation only cares about a subset of the iterations; different
	// invocations care about mutually exclusive iterations. But in my use case, each loop has a
	// small number of iterations (e.g., tens to hundreds at worst), so I don't care about the
	// inefficiency.
outer:
	for agentI, agent := range cfg.Agents {
		for specI, spec := range trace.Specs {
			for hostResI, hostResources := range cfg.HostResources {
				clusterIdx := agentI*len(trace.Specs)*len(cfg.HostResources) + specI*len(cfg.HostResources) + hostResI
				if clusterIdx < startClusterIdx {
					continue
				}
				if clusterIdx >= endClusterIdx {
					break outer
				}
				clusters[clusterIdx-startClusterIdx] = newClusterOrDie(ctx, spec.SchedulingAlgo, agent, spec.NumHosts, hostResources, trace.CXLMemPercent)
			}
		}
	}

	return clusters
}

func newClusterOrDie(ctx context.Context, schedAlgo string, agent agentCfg, numHosts int, hostResources hostResourcesCfg, cxlMemPercent float64) *cluster {
	agents := make([]hostAgent, numHosts)
	hosts := make([]runtime.Object, numHosts)

	mi := generateMachineInfo(&hostResources, cxlMemPercent)

	hostCPUs := int64(hostResources.NumSockets) * int64(hostResources.SncWays) * int64(hostResources.CpusPerNNUMA)
	hostNormalBytes := int64(0)
	hostCXLBytes := int64(0)
	for _, node := range mi.Topology {
		if len(node.Cores) > 0 {
			hostNormalBytes += int64(node.Memory)
		} else {
			hostCXLBytes += int64(node.Memory)
		}
	}

	for i := range numHosts {
		agents[i] = newHostAgentOrDie(mi, agent.TopologyManagerPolicy, agent.TopologyManagerOptions)
		if agent.Name == "stinglet" {
			hosts[i] = newHost(fmt.Sprintf("host-%d", i), hostNormalBytes, hostCXLBytes, hostCPUs)
		} else {
			hosts[i] = newHost(fmt.Sprintf("host-%d", i), hostNormalBytes+hostCXLBytes, 0, hostCPUs)
		}
	}

	return &cluster{
		schedAlgo:                     schedAlgo,
		agentName:                     agent.Name,
		hostType:                      hostResources.Name,
		agents:                        agents,
		totHostMemBytes:               hostNormalBytes + hostCXLBytes,
		hostNormalMemBytes:            hostNormalBytes,
		hostCXLMemBytes:               hostCXLBytes,
		totHostCPUs:                   hostCPUs,
		agentRejectReasonToCount:      make(map[string]uint64),
		scheduler:                     newSchedulerOrDie(ctx, schedAlgo, hosts, agent.Name == "stinglet"),
		admittedVMIDToHost:            make(map[int64]int),
		admittedVMIDToPod:             make(map[int64]*v1.Pod),
		curHostsWorthOfMemUtilSamples: make([]float64, 0, 250),
	}
}

func newSchedulerOrDie(ctx context.Context, fitStrategy string, hosts []runtime.Object, wantFarMem bool) *scheduler.Scheduler {
	var fitStrategyType schedcfg.ScoringStrategyType
	scoringPlugins := []schedcfg.Plugin{{Name: "NodeResourcesFit", Weight: 1}}
	scoringPluginsCfgs := []schedcfg.PluginConfig{}

	switch strings.ToLower(strings.TrimSpace(fitStrategy)) {
	case "mostallocated":
		fitStrategyType = schedcfg.MostAllocated
	case "leastallocated":
		fitStrategyType = schedcfg.LeastAllocated
		// By default in K8s Least allocated goes together with the NodeResourcesBalancedAllocation
		// plugin and we stick to the defaults as much as possible.
		scoringPlugins = append(scoringPlugins, schedcfg.Plugin{Name: "NodeResourcesBalancedAllocation", Weight: 1})
		scoringPluginsCfgs = append(scoringPluginsCfgs, balanceAllocSchedulingPluginCfg(wantFarMem))
	default:
		log.Fatalf("SIM: Received request to create scheduler with fit strategy %s, only supported "+
			"strategies are LeastAllocated and MostAllocated", fitStrategy)
	}
	scoringPluginsCfgs = append(scoringPluginsCfgs, resourceFitSchedulingPluginCfg(fitStrategyType))

	// Load default namespace and cluster nodes in the scheduler in-memory view of the cluster.
	var objs []runtime.Object
	objs = append(objs, &v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ""}})
	objs = append(objs, hosts...)
	client := clientsetfake.NewClientset(objs...)
	informerFactory := informers.NewSharedInformerFactory(client, 0)

	broadcaster := events.NewBroadcaster(nopEventSink{})

	nodesToScore := int32(10)
	s, err := scheduler.New(
		ctx,
		client,
		informerFactory,
		nil,
		profile.NewRecorderFactory(broadcaster),
		scheduler.WithPercentageOfNodesToScore(&nodesToScore),
		scheduler.WithProfiles(
			// We don't want to be attacked on the choice of the scheduling policy. So we pass the
			// "default" K8s scheduler, i.e., enable all default plugins. Note that we don't
			// actually pass all default plugins, because some are out of scope. i.e. in our
			// experiments pods only request CPUs and memory, not storage, so we disable all plugins
			// dealing with storage volumes are disabled. QueueSort and Bind plugins we actually
			// don't need, but scheduler.New(...) fails without them.
			schedcfg.KubeSchedulerProfile{SchedulerName: miniDefaultK8sScheduler,
				Plugins: &schedcfg.Plugins{
					QueueSort: schedcfg.PluginSet{Enabled: []schedcfg.Plugin{{Name: "PrioritySort"}}},
					Bind:      schedcfg.PluginSet{Enabled: []schedcfg.Plugin{{Name: "DefaultBinder"}}},
					PreFilter: schedcfg.PluginSet{Enabled: []schedcfg.Plugin{{Name: "NodeResourcesFit"}}},
					Filter:    schedcfg.PluginSet{Enabled: []schedcfg.Plugin{{Name: "NodeResourcesFit"}}},
					Score:     schedcfg.PluginSet{Enabled: scoringPlugins},
				},
				PluginConfig: scoringPluginsCfgs,
			},
		),
	)
	if err != nil {
		log.Fatalf("SIM: Failed to instantiate K8s scheduler: %v\n", err)
	}

	informerFactory.Start(ctx.Done())
	informerFactory.WaitForCacheSync(ctx.Done())

	return s
}

func balanceAllocSchedulingPluginCfg(wantFarMem bool) schedcfg.PluginConfig {
	rs := []schedcfg.ResourceSpec{
		{Name: "cpu", Weight: 1},
		{Name: "memory", Weight: 1},
	}
	if wantFarMem {
		rs = append(rs, schedcfg.ResourceSpec{Name: farMemK8sSchedResource, Weight: 1})
	}
	return schedcfg.PluginConfig{
		Name: "NodeResourcesBalancedAllocation",
		Args: &schedcfg.NodeResourcesBalancedAllocationArgs{
			Resources: rs,
		},
	}
}

func resourceFitSchedulingPluginCfg(fitType schedcfg.ScoringStrategyType) schedcfg.PluginConfig {
	return schedcfg.PluginConfig{
		Name: "NodeResourcesFit",
		Args: &schedcfg.NodeResourcesFitArgs{
			ScoringStrategy: &schedcfg.ScoringStrategy{
				Type: fitType,
				Resources: []schedcfg.ResourceSpec{
					{Name: "cpu", Weight: 1},
					{Name: "memory", Weight: 1},
				},
			},
		},
	}
}

var _ events.EventSink = nopEventSink{}

// K8s fake event sink for testing records all events. It's not a viable option for us, because in
// our simulation traces we might have a lot of events, so memory footprint might be a problem.
// Since we don't care about events, our fake sink discards them silently.
type nopEventSink struct{}

func (n nopEventSink) Create(_ context.Context, e *eventsv1.Event) (*eventsv1.Event, error) {
	return e, nil
}

func (n nopEventSink) Patch(_ context.Context, e *eventsv1.Event, _ []byte) (*eventsv1.Event, error) {
	return e, nil
}

func (n nopEventSink) Update(_ context.Context, e *eventsv1.Event) (*eventsv1.Event, error) {
	return e, nil
}

// NOTE: this code assumes the topology is either the one in VLAB, or the one in S4. It does not
// generalize to arbitrary topologies.
func generateMachineInfo(cfg *hostResourcesCfg, cxlMemRatio float64) *cadvisorapi.MachineInfo {
	// By "Cores" we mean physical cores, while cadvisor means hyperthreads.
	numCores := cfg.NumSockets * cfg.SncWays * cfg.CpusPerNNUMA / threadsPerCore
	// +1 for the zNUMA.
	nodes := make([]cadvisorapi.Node, cfg.NumSockets*cfg.SncWays+1)

	// round up to prevent the scheduler from sending us more requests than the host has.
	perNNUMABytes := uint64(float64(cfg.GiBsPerNNUMA)*(1<<30)*(1-cxlMemRatio)) + 1

	// sockID and nodeID are global, while coreID and thdID are per-node and per-core, respectively.
	for sockID := range cfg.NumSockets {
		for i := range cfg.SncWays {
			nodeID := sockID*cfg.SncWays + i
			cores := make([]cadvisorapi.Core, cfg.CpusPerNNUMA/threadsPerCore)
			for coreID := range cores {
				cores[coreID].Id = coreID
				cores[coreID].SocketID = sockID
				cores[coreID].Threads = make([]int, threadsPerCore)
				for thdID := range threadsPerCore {
					cores[coreID].Threads[thdID] = nodeID*len(cores) + coreID + thdID*numCores
				}
			}
			nodes[nodeID] = cadvisorapi.Node{
				Id:     nodeID,
				Cores:  cores,
				Memory: perNNUMABytes,
			}
		}
	}

	// Add the one and only zNUMA.
	nodes[len(nodes)-1] = cadvisorapi.Node{
		Id: len(nodes) - 1,
		// round up to prevent the scheduler from sending us more requests than the host has.
		Memory: uint64(float64(cfg.GiBsPerNNUMA)*(1<<30)*float64(len(nodes)-1)*cxlMemRatio) + 1,
	}

	// Set NUMA distances.
	// We assume there are only either 2 or 4 nNUMAs.
	// We also assume the zNUMA is directly connected only to socket 1 and not to the other.
	for i := range nodes {
		d := make([]uint64, len(nodes))
		for j := range nodes {
			if j == i {
				d[j] = intraNUMADistance
			} else if len(nodes[i].Cores) == 0 {
				// If we're here i the zNUMA.
				if j >= len(nodes)/2 {
					d[j] = intraSocketDistance + zNUMADistancePenalty
				} else {
					d[j] = outOfSocketDistance + zNUMADistancePenalty
				}
			} else if len(nodes[j].Cores) == 0 {
				// If we're here j the zNUMA.
				if i >= len(nodes)/2 {
					d[j] = intraSocketDistance + zNUMADistancePenalty
				} else {
					d[j] = outOfSocketDistance + zNUMADistancePenalty
				}
			} else if nodes[i].Cores[0].SocketID == nodes[j].Cores[0].SocketID {
				d[j] = intraSocketDistance
			} else {
				d[j] = outOfSocketDistance
			}
		}
		nodes[i].Distances = d
	}

	return &cadvisorapi.MachineInfo{
		Topology:         nodes,
		NumSockets:       cfg.NumSockets,
		NumPhysicalCores: numCores,
		// cadvisor confusingly uses "cores" to mean "threads" here.
		NumCores:       numCores * threadsPerCore,
		MemoryCapacity: (uint64(len(nodes)-1) * perNNUMABytes) + nodes[len(nodes)-1].Memory,
	}
}
