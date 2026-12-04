package main

import (
	"database/sql"
	"fmt"
	"io"
	"testing"

	"github.com/go-logr/logr"
	"k8s.io/klog/v2"
)

func TestPrepareWorkOrDie(t *testing.T) {
	klog.SetOutput(io.Discard)
	klog.SetLogger(logr.Discard())

	tests := []struct {
		name string

		numTraces           int
		numWorkers          int
		numClustersPerTrace int

		wantWorks     []wantWork
		wantLeftovers []int
	}{
		{
			name:                "W == T: every work item reads and processes one trace",
			numTraces:           3,
			numWorkers:          3,
			numClustersPerTrace: 2,
			wantWorks: []wantWork{
				readAndProcessWork(0, 0, 1),
				readAndProcessWork(1, 0, 1),
				readAndProcessWork(2, 0, 1),
			},
		},
		{
			name:                "W < T: as W == T, plus leftover work items",
			numTraces:           3,
			numWorkers:          2,
			numClustersPerTrace: 2,
			wantWorks: []wantWork{
				readAndProcessWork(0, 0, 1),
				readAndProcessWork(1, 0, 1),
				readAndProcessWork(2, 0, 1),
			},
			wantLeftovers: []int{2},
		},
		{
			name:                "T < W < 2T: only the first W-T traces have a processor",
			numTraces:           3,
			numWorkers:          4,
			numClustersPerTrace: 2,
			wantWorks: []wantWork{
				readWork(0),
				readAndProcessWork(1, 0, 1),
				readAndProcessWork(2, 0, 1),
				processWork(0, 0, 1),
			},
		},
		{
			name:                "W == 2T: one processor per trace",
			numTraces:           2,
			numWorkers:          4,
			numClustersPerTrace: 2,
			wantWorks: []wantWork{
				readWork(0),
				readWork(1),
				processWork(0, 0, 1),
				processWork(1, 0, 1),
			},
		},
		{
			name:                "W == 3T: two processors per trace",
			numTraces:           2,
			numWorkers:          6,
			numClustersPerTrace: 2,
			wantWorks: []wantWork{
				readWork(0),
				readWork(1),
				processWork(0, 0),
				processWork(1, 0),
				processWork(0, 1),
				processWork(1, 1),
			},
		},
		{
			name:                "W == 2.5T: the first trace has one more processor than the second",
			numTraces:           2,
			numWorkers:          5,
			numClustersPerTrace: 2,
			wantWorks: []wantWork{
				readWork(0),
				readWork(1),
				processWork(0, 0),
				processWork(1, 0, 1),
				processWork(0, 1),
			},
		},
		{
			name:                "processors of a trace get different numbers of clusters",
			numTraces:           1,
			numWorkers:          4,
			numClustersPerTrace: 5,
			wantWorks: []wantWork{
				readWork(0),
				processWork(0, 0, 1),
				processWork(0, 2, 3),
				processWork(0, 4),
			},
		},
		{
			name:                "more processors than clusters: a processor gets no cluster",
			numTraces:           1,
			numWorkers:          4,
			numClustersPerTrace: 2,
			wantWorks: []wantWork{
				readWork(0),
				processWork(0, 0),
				processWork(0, 1),
				processWork(0),
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()

			cfg := newPrepareWorkTestCfg(tc.numTraces, tc.numClustersPerTrace)

			// prepareWorkOrDie only stores the DB handle in the work items that read a trace, it
			// never uses it, so a handle that isn't connected to anything is enough.
			db := new(sql.DB)

			works, leftovers := prepareWorkOrDie(ctx, db, cfg, tc.numWorkers)

			if len(works) != len(tc.wantWorks) {
				t.Fatalf("got %d work items, want %d", len(works), len(tc.wantWorks))
			}

			for i, want := range tc.wantWorks {
				checkWork(t, i, works[i], want, cfg, db)
			}

			checkReadersAreWiredToProcessors(t, works, tc.wantWorks)

			checkLeftovers(t, leftovers, tc.wantLeftovers)
		})
	}
}

// wantWork describes the work item that prepareWorkOrDie is expected to return at a given index.
type wantWork struct {
	// Index of the trace the work item is for.
	trace int

	// Whether the work item reads the trace, i.e. its type is read or read+process.
	reads bool

	// Indices, among the clusters of the trace, of the clusters the work item must have, in order.
	// Empty for work items of type read, and for processors that get no cluster.
	clusters []int
}

// Shorthands to make the tables of expected work items easier to read.

func readWork(trace int) wantWork {
	return wantWork{trace: trace, reads: true}
}

func readAndProcessWork(trace int, clusters ...int) wantWork {
	return wantWork{trace: trace, reads: true, clusters: clusters}
}

func processWork(trace int, clusters ...int) wantWork {
	return wantWork{trace: trace, clusters: clusters}
}

// newPrepareWorkTestCfg returns a config with numTraces traces, each with numClustersPerTrace
// clusters. The clusters are as small as possible, since the tests are about how work is
// distributed, not about the clusters themselves.
//
// A trace has one cluster per combination of spec, agent and host resources. The config has one
// spec per trace and one host resources entry, so the number of clusters of a trace is the number
// of agents, and the cluster with index i of each trace is the one with agent testAgentName(i).
func newPrepareWorkTestCfg(numTraces, numClustersPerTrace int) *Cfg {
	cfg := &Cfg{
		// The stinglet agent only supports the topologies of our two testbeds. This is the one with
		// the fewest NUMA nodes (two sockets without sub-NUMA clustering), shrunk in CPUs and memory.
		HostResources: []hostResourcesCfg{
			{Name: "tiny-vlab", NumSockets: 2, SncWays: 1, CpusPerNNUMA: 4, GiBsPerNNUMA: 1},
		},
	}

	for i := range numTraces {
		cfg.Traces = append(cfg.Traces, &traceCfg{
			MachineID: testMachineID(i),
			Specs:     []*clusterSpec{{NumHosts: 1, SchedulingAlgo: "MostAllocated"}},
		})
	}

	for i := range numClustersPerTrace {
		cfg.Agents = append(cfg.Agents, agentCfg{Name: testAgentName(i), TopologyManagerPolicy: "none"})
	}

	return cfg
}

// testMachineID returns the machine ID of the trace with index traceIdx in the test config. It's
// different from the index, so that a work item with the index in place of the ID is caught.
func testMachineID(traceIdx int) int {
	return 100 + traceIdx
}

func testAgentName(clusterIdx int) string {
	return fmt.Sprintf("agent-%d", clusterIdx)
}

func checkWork(t *testing.T, idx int, got work, want wantWork, cfg *Cfg, db *sql.DB) {
	t.Helper()

	if wantMachineID := cfg.Traces[want.trace].MachineID; got.machineID != wantMachineID {
		t.Fatalf("work item %d: got machine ID %d, want %d (trace %d)",
			idx, got.machineID, wantMachineID, want.trace)
	}

	if want.reads {
		if got.db != db {
			t.Fatalf("work item %d: want it to read its trace, but it doesn't have the DB handle", idx)
		}
		if got.inChan != nil {
			t.Fatalf("work item %d: it reads its trace, so it must not have an input channel", idx)
		}
	} else {
		if got.db != nil {
			t.Fatalf("work item %d: want it to only process, but it has a DB handle", idx)
		}
		if got.inChan == nil {
			t.Fatalf("work item %d: it only processes, so it must have an input channel", idx)
		}
		if len(got.outChans) != 0 {
			t.Fatalf("work item %d: it only processes, but it has %d output channels",
				idx, len(got.outChans))
		}
	}

	if len(got.clusters) != len(want.clusters) {
		t.Fatalf("work item %d: got %d clusters, want %d", idx, len(got.clusters), len(want.clusters))
	}
	for i, wantClusterIdx := range want.clusters {
		c := got.clusters[i]
		if c == nil {
			t.Fatalf("work item %d: cluster at position %d is nil", idx, i)
		}
		// In these tests, the clusters differ ONLY by their agent. Yes, it sucks, but
		// given the time I had this was the best I could get Claude to do.
		if wantAgent := testAgentName(wantClusterIdx); c.agentName != wantAgent {
			t.Fatalf("work item %d: cluster at position %d is the one with agent %q, want %q",
				idx, i, c.agentName, wantAgent)
		}
	}
}

// checkReadersAreWiredToProcessors checks that the work item that reads a trace has one output
// channel for each work item that only processes that trace, and that an event sent on the
// channel reaches that work item.
func checkReadersAreWiredToProcessors(t *testing.T, works []work, wantWorks []wantWork) {
	t.Helper()

	for readerIdx, wantReader := range wantWorks {
		if !wantReader.reads {
			continue
		}

		var processorsIdxs []int
		for i, w := range wantWorks {
			if !w.reads && w.trace == wantReader.trace {
				processorsIdxs = append(processorsIdxs, i)
			}
		}

		outChans := works[readerIdx].outChans
		if len(outChans) != len(processorsIdxs) {
			t.Fatalf("work item %d (reader of trace %d): got %d output channels, want %d",
				readerIdx, wantReader.trace, len(outChans), len(processorsIdxs))
		}

		for i, processorIdx := range processorsIdxs {
			// Every channel carries a different event, to catch channels wired to the wrong
			// processor.
			sent := traceEvent{vmID: int64(1000*readerIdx + processorIdx)}

			select {
			case outChans[i] <- sent:
			default:
				t.Fatalf("work item %d: can't send on output channel %d", readerIdx, i)
			}

			select {
			case received := <-works[processorIdx].inChan:
				if received.vmID != sent.vmID {
					t.Fatalf("work item %d: received event %d, want the one sent by work item %d (%d)",
						processorIdx, received.vmID, readerIdx, sent.vmID)
				}
			default:
				t.Fatalf("work item %d: didn't receive the event sent by work item %d on its output "+
					"channel %d", processorIdx, readerIdx, i)
			}
		}
	}
}

func checkLeftovers(t *testing.T, got map[int]struct{}, want []int) {
	t.Helper()

	if len(got) != len(want) {
		t.Fatalf("got leftover work items %v, want %v", got, want)
	}
	for _, idx := range want {
		if _, ok := got[idx]; !ok {
			t.Fatalf("got leftover work items %v, want %v", got, want)
		}
	}
}
