package main

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"strings"

	cadvisorapi "github.com/google/cadvisor/info/v1"
	v1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/informers"
	clientsetfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/events"
	"k8s.io/kubernetes/pkg/scheduler"
	schedcfg "k8s.io/kubernetes/pkg/scheduler/apis/config"
	"k8s.io/kubernetes/pkg/scheduler/profile"
)

// prepareWorkOrDie returns a slice with structs of type "work". Those work items represent all
// the work that needs to be done during the simulation. i.e., the simulation completes when all
// works in the returned slice have been completed. Before you read this comment it's recommended
// that you read the comment on type work.
//
// Let T = number of traces to simulate and W = number of workers. If W <= T, T work items
// are returned; if W > T, W work items are returned. Each work item is for a single trace; work
// items 0, T, 2T, ... are for trace 0, work items 1, T+1, 2T+1, ... are for trace 1, and so on.
// Note that some traces can have more work items than others. e.g., with T = 2 and W = 3, trace 0
// has 2 work items, trace 1 only 1.
//
// When launched, the generic worker i begins working on the work item with index i.
//
// If W == T, all work items are of type read+process: each worker reads trace events and directly
// processes them. The same is true if W < T, but in that case some workers need to work on more
// than one work item. Exclusively in this case, prepareWorkOrDie returns a non-empty set ("leftover
// set") as second argument, with the indices of the work items on which no worker can start to work
// immediately. As soon as a worker is done on a work item, it extracts (and removes) one index from
// the leftover set, and begins working on the corresponding work item.
//
// If W > T, at least 1 trace has two or more work items. Traces with just 1 work item still
// behave as described above (the work item acts as both read and process work). Traces with more
// than one work item split the work: the work item with the lowest index is the read work, whereas
// all the other work items for that trace are process work. If a trace has multiple clusters (C)
// and multiple processors (P), the clusters are distributed among its processors as evenly as
// possible: each processors gets at least C / P clusters, and if there's a remainder R, R
// processors (those with the lowest indices) get one more cluster than the others. In the
// degenerate case of P > C, P-C processors are given 0 clusters, and they process trace events by
// silently ignoring them, which albeit wasteful (their goroutine do nothing), doesn't violate
// correctness.
func prepareWorkOrDie(ctx context.Context, db *sql.DB, cfg *Cfg, numWorkers int) ([]work, map[int]struct{}) {
	numWorkItems := max(numWorkers, len(cfg.Traces))
	workItems := make([]work, len(cfg.Traces), numWorkItems)

	// Prepare "read" work items. If there aren't enough workers to have separate
	// readers and processors, some "read" work items will also act as "process"
	// work items.
	for i, t := range cfg.Traces {
		w := work{
			machineID:          t.MachineID,
			logginPeriodEvents: midToLoggingPeriod[t.MachineID],
			db:                 db,
		}

		readerAlsoProcesses := i >= numWorkers-len(cfg.Traces)
		if readerAlsoProcesses {
			// If we're here readers of trace events are also processors of events,
			// so the work item comprises both "read" and "process" work. We've
			// already added the read work earlier, we now add the "process" work,
			// which concretely consists of one or more "clusters".
			numClusters := len(t.Specs) * len(cfg.Agents) * len(cfg.HostResources)
			w.clusters = newClustersForProcessorOrDie(ctx, cfg, t, 0, numClusters)
		}

		workItems[i] = w
	}

	// Now, generate work items that are only of type "process".
	for i := len(cfg.Traces); i < numWorkers; i++ {
		// get the index of the trace this this worker must process.
		traceIdx := i % len(cfg.Traces)

		w, processorEventsChan := newWorkForProcessor(ctx, cfg, traceIdx, numWorkers, i)
		workItems = append(workItems, w)

		// wire the out channel for the corresponding reader.
		workItems[traceIdx].outChans = append(workItems[traceIdx].outChans, processorEventsChan)
	}

	// The following loop runs only when there are less workers than traces.
	// In that case, the number of work items is the same as the number of
	// traces, which means that there are more work items than workers. Thus,
	// some workers must process more than one work item. But a worker can
	// process only one work item at a time, and we don't know ahead of time
	// which worker will finish its first work item first, so assigning the
	// extra work items to workers now would be inefficient: worker i could be
	// assigned 2 work items, worker j only 1, but j could finish its only work
	// item much earlier than worker i, so it could already start working on i's
	// second work item, and the simulation would finish faster. We take the
	// following approach. Worker i always starts working on work item at index
	// i. As soon as a worker is done with its current work item, it checks
	// whether there are any leftover work items (i.e., those with index >= w,
	// where w is the number of workers). If it finds one, it begins work on
	// that work item (and removes it from the set of leftover work items).
	workLeftovers := make(map[int]struct{})
	for i := numWorkers; i < len(cfg.Traces); i++ {
		workLeftovers[i] = struct{}{}
	}

	return workItems, workLeftovers
}

// newWorkForProcessor returns the work item for a processor-only worker, and the send side of the
// channel that the worker receives trace events from (to be wired to the trace's reader).
func newWorkForProcessor(ctx context.Context, cfg *Cfg, traceIdx, numWorkers, workerIdx int) (work, chan<- traceEvent) {
	t := cfg.Traces[traceIdx]
	startClusterIdx, endClusterIdx := clusterIndicesForProcessor(cfg, numWorkers, workerIdx)
	clusters := newClustersForProcessorOrDie(ctx, cfg, t, startClusterIdx, endClusterIdx)
	ch := make(chan traceEvent, eventsBufferLength)
	w := work{
		machineID:          t.MachineID,
		logginPeriodEvents: midToLoggingPeriod[t.MachineID],
		inChan:             ch,
		clusters:           clusters,
	}
	return w, ch
}

// clusterIndicesForProcessor returns the range [startClusterIdx, endClusterIdx) of the indices of
// the clusters that the processor with index workerIdx must process.
// workerIdx must be >= len(cfg.Traces): the work items before that are the trace readers.
//
// Processors are assigned to traces round-robin, and the clusters of a trace are split as evenly
// as possible among the processors of that trace.
func clusterIndicesForProcessor(cfg *Cfg, numWorkers, workerIdx int) (startClusterIdx, endClusterIdx int) {
	// Glossary: "proc" = "processor"

	numTraces := len(cfg.Traces)
	traceIdx := workerIdx % numTraces
	trace := cfg.Traces[traceIdx]

	// Each trace has (roughly) the same number of workers: numWorkers / numTraces.
	// But one worker of the trace is the reader of the trace, not a processor, thus the "-1".
	// Furthermore, if the number of workers is not a multiple of the number of traces, some traces
	// have one extra worker. More precisely, if d = numWorkers % numTraces, there are "d" excess
	// workers. To distribute workers as evenly as possible among traces, we assign one such
	// additional worker (which acts as processor) to the traces with index [0,d), hence the "if"
	// that increments the number of processors.
	numTraceProcs := (numWorkers / numTraces) - 1
	if traceIdx < numWorkers%numTraces {
		numTraceProcs++
	}

	numTraceClusters := len(trace.Specs) * len(cfg.Agents) * len(cfg.HostResources)

	// Now, determine which clusters this processor must process. Ideally,
	// each processor processes the same number of clusters:
	// num clusters / num processors. But the number of clusters might not be a
	// multiple of the number of processors => there can be an excess of
	// X clusters that must be distributed among processors. To keep the workload
	// of each processor as balanced as possible, we distribute each of the X
	// excess clusters to the processors with index [0,X): those processors thus
	// process one more cluster than the others. If there are C clusters in
	// total (with indices [0,C)), each processor processes a contiguous subset
	// of clusters. e.g., if processors 0 and 1 must process W clusters each,
	// processor 0 processes clusters [0,W), processor 1 processes clusters
	// [W,2W), etc... . If processor 0 must process W+1 clusters and processor 1
	// only W, then they process clusters [0, W+1) and [W+1, 2W+1) respectively.
	procIdx := (workerIdx / numTraces) - 1
	numProcClusters := numTraceClusters / numTraceProcs
	numExcessClusters := numTraceClusters % numTraceProcs
	if procIdx < numExcessClusters {
		numProcClusters++
	}
	startClusterIdx = procIdx * numProcClusters
	if procIdx >= numExcessClusters {
		startClusterIdx += numExcessClusters
	}
	endClusterIdx = startClusterIdx + numProcClusters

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
