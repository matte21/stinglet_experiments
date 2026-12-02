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
	"sync"

	"github.com/go-logr/logr"
	v1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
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
