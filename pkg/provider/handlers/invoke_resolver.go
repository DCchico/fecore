package handlers

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"strings"
	"syscall"
	"time"

	"github.com/containerd/containerd"
	gocni "github.com/containerd/go-cni"
	fecore "github.gatech.edu/faasedge/fecore/pkg"
	"github.gatech.edu/faasedge/fecore/pkg/provider/observe"
	"github.gatech.edu/faasedge/fecore/pkg/semaphore"
	"github.gatech.edu/faasedge/fecore/pkg/timec"
)

func tracedSleep(ctx context.Context, d time.Duration) bool {
	if !observe.Enabled() {
		return sleepWithin(ctx, d)
	}
	started := time.Now()
	ok := sleepWithin(ctx, d)
	if rec := observe.From(ctx); rec != nil {
		rec.AddSleep(time.Since(started))
	}
	return ok
}

// sleepWithin waits for d or for ctx to end. A false result means the caller
// must stop: the request deadline or client cancellation already fired.
func sleepWithin(ctx context.Context, d time.Duration) bool {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return false
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// pollUntil returns when poll is true. Cancellation and the request deadline
// both end the wait with ctx.Err(); the caller has not been given a replica.
func pollUntil(ctx context.Context, interval time.Duration, poll func() bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		if poll() {
			return nil
		}
		if !sleepWithin(ctx, interval) {
			return ctx.Err()
		}
	}
}

const watchdogPort = 8080

type InvokeResolver struct {
	client        *containerd.Client
	cni           gocni.CNI
	fs            *FunctionStore
	materializeFn func(context.Context, SoleHold) PublicationOutcome
}

// Define DependencyInfo struct to match the JSON structure
type DependencyInfo struct {
	SenderVDAG string `json:"sender_vdag"`
	SenderSeq  string `json:"sender_seq"`
	FecoreIP   string `json:"fecore_ip"`
	FecorePort string `json:"fecore_port"`
}

// DataCentricDependency represents the parsed data-centric dependency information
type DataCentricDependency struct {
	SenderVDAG string
	SenderSeq  string
	Key        string
}

func parseDataCentricDependency(dep string) (*DataCentricDependency, error) {
	parts := strings.Split(dep, "+")
	if len(parts) != 5 {
		return nil, fmt.Errorf("invalid data-centric dependency format: expected 5 parts, got %d", len(parts))
	}

	return &DataCentricDependency{
		SenderVDAG: parts[1],
		SenderSeq:  parts[2],
		Key:        parts[4],
	}, nil
}

func NewInvokeResolver(client *containerd.Client, cni gocni.CNI, fs *FunctionStore) *InvokeResolver {
	return &InvokeResolver{client: client, cni: cni, fs: fs}
}

func (i *InvokeResolver) Resolve(functionName string, requestID string, dependencies []DependencyInfo, vDAGID string,
	sequenceID string, releaseLocalState bool, reserveLocalState bool, dataCentricDependency string, ctx context.Context) (url.URL, bool, bool, error) {

	defer timec.RecordDuration("(invoke_resolver.go) Resolve() <requestID="+requestID+">", time.Now())
	if ctx == nil {
		ctx = context.Background()
	}
	actualFunctionName := functionName
	log.Printf("[Resolve] Resolving <function=%q, vDAGID=%s, sequenceID=%s> (requestID=%s)\n", actualFunctionName, vDAGID, sequenceID, requestID)

	// Handle dependencies if provided
	if len(dependencies) > 0 {
		if rec := observe.From(ctx); rec != nil {
			rec.Path = "named_owner"
		}
		dep := dependencies[0]
		log.Printf("[Resolve] Handling dependency direct mode - SenderVDAG: %s, SenderSeq: %s", dep.SenderVDAG, dep.SenderSeq)
		for {
			// Check before GetInvocationDetails: that call claims an idle
			// predecessor container, and a canceled request must not keep it.
			if err := ctx.Err(); err != nil {
				log.Printf("[Resolve] dependency wait canceled requestID=%s err=%v", requestID, err)
				return url.URL{}, false, false, fmt.Errorf("dependency wait canceled: %w", err)
			}
			containerIP, isRunning := i.fs.claimPredecessor(actualFunctionName, dep.SenderVDAG, dep.SenderSeq, !skipGenericReserve(ctx))
			if containerIP == "Unknown" {
				// The recorded container is gone. Another replica does not
				// hold this predecessor, so the call must not run there.
				log.Printf("[Resolve] predecessor container is not claimable; not selecting another replica requestID=%s vDAG=%s seq=%s predecessor=%s/%s", requestID, vDAGID, sequenceID, dep.SenderVDAG, dep.SenderSeq)
				return url.URL{}, false, false, fmt.Errorf("predecessor container is not claimable")
			} else if !isRunning && containerIP != "" {
				log.Printf("[Resolve] Using idle dependent container %s - SenderVDAG: %s, SenderSeq: %s", containerIP, dep.SenderVDAG, dep.SenderSeq)
				// Use the idle container
				replicaIP := containerIP
				if rec := observe.From(ctx); rec != nil {
					rec.Container = replicaIP
				}
				coldStart := false
				i.fs.RecordInvocationDetails(functionName, vDAGID, sequenceID, replicaIP, releaseLocalState, reserveLocalState)
				i.noteDirectHold(ctx, replicaIP)
				log.Printf("[Resolve] Recorded invocation dependency details for Function '%s' <vDAGID=%s, sequenceID=%s, containerIP=%s>", functionName, vDAGID, sequenceID, replicaIP)

				urlStr := fmt.Sprintf("http://%s:%d", replicaIP, watchdogPort)
				urlRes, err := url.Parse(urlStr)
				if err != nil {
					_ = i.fs.UpdateReplicaStatusInactive(actualFunctionName, replicaIP, requestID)
					return url.URL{}, false, true, err
				}
				LogOccupancy("claim", requestID, actualFunctionName, vDAGID, sequenceID, i.fs.ContainerByIP(replicaIP), replicaIP, "claimed")
				return *urlRes, coldStart, true, nil
			} else if !isRunning && containerIP == "" {
				log.Printf("[Resolve] Dependent container has not been executed yet - SenderVDAG: %s, SenderSeq: %s", dep.SenderVDAG, dep.SenderSeq)
				if !tracedSleep(ctx, 10*time.Millisecond) {
					log.Printf("[Resolve] dependency wait canceled requestID=%s err=%v", requestID, ctx.Err())
					return url.URL{}, false, false, fmt.Errorf("dependency wait canceled: %w", ctx.Err())
				}
			} else {
				log.Printf("[Resolve] Dependent container %s is running - SenderVDAG: %s, SenderSeq: %s", containerIP, dep.SenderVDAG, dep.SenderSeq)
				if !tracedSleep(ctx, 3*time.Millisecond) {
					log.Printf("[Resolve] dependency wait canceled requestID=%s err=%v", requestID, ctx.Err())
					return url.URL{}, false, false, fmt.Errorf("dependency wait canceled: %w", ctx.Err())
				}
			}
		}
	} else if dataCentricDependency != "" {
		if rec := observe.From(ctx); rec != nil && rec.Path == "" {
			rec.Path = "data_centric"
		}
		log.Printf("[Resolve] Handling data-centric dependency - dataCentricDependency: %s", dataCentricDependency)
		var sem *semaphore.Semaphore
		var err error
		// Parse the data-centric dependency string
		dep, err := parseDataCentricDependency(dataCentricDependency)
		if err != nil {
			log.Printf("[Resolve] Error parsing data-centric dependency: %v", err)
			return url.URL{}, false, false, err
		}

		log.Printf("[Resolve] Parsed dependency - SenderVDAG: %s, SenderSeq: %s, Key: %s",
			dep.SenderVDAG, dep.SenderSeq, dep.Key)

		// Construct semaphore name
		semName := fmt.Sprintf("/%s_%s_%s_sem", dep.Key, dep.SenderVDAG, dep.SenderSeq)
		log.Printf("[Resolve] Attempting to check semaphore: %s", semName)

		// The previous invocation creates this semaphore when its state is
		// committed. Wait for that, but do not spin forever: a name mismatch
		// used to pin the provider until it was restarted.
		deadline := time.Now().Add(30 * time.Second)
		nextLog := time.Time{}
		for {
			sem, err = openSharedSemaphore(semName, semaphore.O_RDWR, 0)
			if err != nil {
				if errors.Is(err, syscall.ENOENT) {
					if err := ctx.Err(); err != nil {
						log.Printf("[Resolve] data-centric wait canceled requestID=%s err=%v", requestID, err)
						return url.URL{}, false, false, fmt.Errorf("data-centric wait canceled: %w", err)
					}
					if time.Now().After(deadline) {
						log.Printf("[Resolve] Timed out waiting for semaphore %s", semName)
						return url.URL{}, false, false, fmt.Errorf("timed out waiting for data-centric semaphore %s", semName)
					}
					if time.Now().After(nextLog) {
						log.Printf("[Resolve] Semaphore %s not yet created, waiting...", semName)
						nextLog = time.Now().Add(time.Second)
					}
					if !tracedSleep(ctx, 20*time.Millisecond) {
						log.Printf("[Resolve] data-centric wait canceled requestID=%s err=%v", requestID, ctx.Err())
						return url.URL{}, false, false, fmt.Errorf("data-centric wait canceled: %w", ctx.Err())
					}
					continue
				}
				log.Printf("[Resolve] Error opening semaphore %s: %v", semName, err)
				return url.URL{}, false, false, fmt.Errorf("failed to open semaphore: %v", err)
			}

			// Try to acquire the semaphore to check its state
			log.Printf("[Resolve] Checking semaphore state...")
			if err := sem.Wait(); err != nil {
				log.Printf("[Resolve] Error checking semaphore %s: %v", semName, err)
				return url.URL{}, false, false, fmt.Errorf("failed to check semaphore: %v", err)
			}

			// Immediately release the semaphore back to the application
			if err := sem.Post(); err != nil {
				log.Printf("[Resolve] Error releasing semaphore %s: %v", semName, err)
				return url.URL{}, false, false, fmt.Errorf("failed to release semaphore: %v", err)
			}

			// Set up cleanup
			defer sem.Close()

			log.Printf("[Resolve] Successfully verified semaphore %s state", semName)
			break
		}
	}

	namespace := getNamespace(functionName, fecore.DefaultFunctionNamespace)

	if strings.Contains(functionName, ".") {
		actualFunctionName = strings.TrimSuffix(functionName, "."+namespace)
	}

	// TODO: Duplicate function name check; Could remove if control plane is bottlenecked by function store
	function, er := i.fs.GetDeployedFunction(actualFunctionName, requestID)
	if er != nil {
		log.Printf("[Invoke] Error retrieving function '%s': %s", actualFunctionName, er)
		return url.URL{}, false, false, er
	}

	var replicaName string
	var replicaIP string
	var err error
	var coldStart bool
	var hasIdle bool

	// Prefer an idle replica. A direct reservation must not grow the deployed
	// replica budget: once that budget is full, wait for a replica that is
	// already part of it instead of creating another CPU and memory allowance.
	for {
		if err := ctx.Err(); err != nil {
			i.fs.AbandonReplicaWait(actualFunctionName, requestID)
			return url.URL{}, false, false, fmt.Errorf("no eligible replica: %w", err)
		}
		replicaName, replicaIP, hasIdle, err = i.fs.GetIdleReplicaAtomic(actualFunctionName, requestID)
		if err != nil {
			log.Printf("[Invoke] Error retrieving idle replica for Function '%s': %s", function.name, err)
			i.fs.AbandonReplicaWait(actualFunctionName, requestID)
			return url.URL{}, false, false, err
		}
		if hasIdle {
			coldStart = false
			log.Printf("[Invoke] Using idle replica '%s' (%s) for Function '%s' <requestID=%s>", replicaName, replicaIP, function.name, requestID)
			break
		}
		if i.fs.AtReplicaBudget(actualFunctionName) {
			if hold, ok := i.fs.NextIdleSoleHold(actualFunctionName); ok {
				matStart := time.Now()
				outcome := i.materialize(ctx, hold)
				if rec := observe.From(ctx); rec != nil {
					rec.AddMaterialize(time.Since(matStart))
				}
				i.fs.CompleteSolePublication(hold, outcome.Status, outcome.Version)
				if outcome.Status == "published" || outcome.Status == "backed" {
					continue
				}
			}
			log.Printf("[Invoke] no eligible replica for Function '%s' within the deployed budget; waiting <requestID=%s>", function.name, requestID)
			if !tracedSleep(ctx, 10*time.Millisecond) {
				i.fs.AbandonReplicaWait(actualFunctionName, requestID)
				return url.URL{}, false, false, fmt.Errorf("no eligible replica: %w", ctx.Err())
			}
			continue
		}
		i.fs.AbandonReplicaWait(actualFunctionName, requestID)
		coldStart = true
		log.Printf("[Invoke] Creating new replica for Function '%s' <requestID=%s>", function.name, requestID)
		break
	}
	if rec := observe.From(ctx); rec != nil {
		if rec.Path == "" {
			rec.Path = "generic"
		}
		if idle, ok := observe.TakeIdle(requestID); ok {
			rec.WaitersAhead = idle.Ahead
			rec.EligibleIdle = idle.Eligible
			rec.SoleHolds = idle.Sole
		}
		rec.Container = replicaIP
		rec.ColdStart = !hasIdle
	}

	if !hasIdle {
		startTime := time.Now()
		replicaName, err = createReplica(i.client, i.cni, i.fs, &function, requestID, true)
		if err != nil {
			log.Printf("[Invoke] Error creating new replica for Function %s: %s", function.name, err)
			return url.URL{}, false, false, err
		}
		timec.RecordDuration("(invoke_resolver.go).Resolve.[CreateReplicaTime] <requestID="+requestID+">", startTime)
		coldStartTime := time.Since(startTime)
		i.fs.dfMu.RLock()
		replicaIP = function.activeReplicas[replicaName]
		i.fs.dfMu.RUnlock()
		i.fs.AddActiveReplica(function.name, replicaName, replicaIP, requestID)
		i.fs.RecordColdStartTime(coldStartTime, requestID)
		log.Printf("[Invoke] Using new replica '%s' (%s) for Function '%s' <requestID=%s>", replicaName, replicaIP, function.name, requestID)
	}

	// Tag if the replica is initialized
	isInitialized := i.fs.IsReplicaInitialized(function.name, replicaIP)

	// Record the invocation details
	i.fs.RecordInvocationDetails(functionName, vDAGID, sequenceID, replicaIP, releaseLocalState, reserveLocalState)
	i.noteDirectHold(ctx, replicaIP)
	log.Printf("[Resolve] Recorded invocation dependency details for Function '%s' <vDAGID=%s, sequenceID=%s, containerIP=%s>", functionName, vDAGID, sequenceID, replicaIP)

	urlStr := fmt.Sprintf("http://%s:%d", replicaIP, watchdogPort)
	urlRes, err := url.Parse(urlStr)
	if err != nil {
		LogOccupancy("claim", requestID, actualFunctionName, vDAGID, sequenceID, replicaName, replicaIP, "ambiguous")
		return url.URL{}, false, false, err
	}

	LogOccupancy("claim", requestID, actualFunctionName, vDAGID, sequenceID, replicaName, replicaIP, "claimed")
	return *urlRes, coldStart, isInitialized, nil
}

func (i *InvokeResolver) noteDirectHold(ctx context.Context, ip string) {
	hold, ok := SoleHoldFromContext(ctx)
	if !ok {
		return
	}
	hold.IP = ip
	i.fs.NoteSoleHold(hold)
}

func (i *InvokeResolver) materialize(ctx context.Context, hold SoleHold) PublicationOutcome {
	if ctx.Err() != nil {
		return PublicationOutcome{Status: "unknown"}
	}
	if i.materializeFn != nil {
		return i.materializeFn(ctx, hold)
	}
	return MaterializeSoleCopy(ctx, hold)
}

func getNamespace(name, defaultNamespace string) string {
	namespace := defaultNamespace
	if strings.Contains(name, ".") {
		namespace = name[strings.LastIndexAny(name, ".")+1:]
	}
	return namespace
}
