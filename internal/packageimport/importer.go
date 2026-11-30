package packageimport

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"octobus/internal/descriptors"
	"octobus/internal/domain"
	"octobus/internal/store"
)

type Importer struct {
	DataDir string
	Store   *store.Store
}

// Imports sharing a data dir must not run at the same time: they use fixed
// staging paths (`.staging-<service id>`, and a single
// `.staging-recursive-import` for every recursive import) and commit through a
// fixed `.previous` backup path. Two concurrent imports therefore delete each
// other's working tree, and can leave a service dir removed while its store row
// survives. Locks are keyed by data dir so separate Importer values pointing at
// the same dir are still serialized. They do not protect against other
// processes using the same data dir, and entries are kept for the life of the
// process: one data dir per process is the norm, and pruning would need
// refcounting because a waiting caller holds the lock it is about to take.
var (
	importLocksMu sync.Mutex
	importLocks   = map[string]chan struct{}{}
)

// importLock returns the lock serializing imports for a data dir, as a channel
// holding at most one token so that a waiter can give up when its caller does.
// The key is resolved to an absolute, symlink-free path so that `./data`,
// `/abs/data` and `/tmp/data` vs `/private/tmp/data` cannot end up with
// separate locks for the same dir.
func importLock(dataDir string) chan struct{} {
	key := importLockKey(dataDir)
	importLocksMu.Lock()
	defer importLocksMu.Unlock()
	lock, ok := importLocks[key]
	if !ok {
		lock = make(chan struct{}, 1)
		importLocks[key] = lock
	}
	return lock
}

// importLockKey resolves dataDir to the key locks are taken under.
//
// The data dir may not exist yet -- the first import creates it. EvalSymlinks
// fails on an absent path, and keying on the unresolved string in that case
// would hand different Importer values different locks depending on call
// order, so instead the longest existing ancestor is resolved and the
// remaining tail is appended: `.../link/data` with `link -> real` and `data`
// not yet created resolves through `link` exactly as it will once `data`
// exists. Resolution never creates anything, so a read-only sweep on a
// misspelled data dir stays read-only.
//
// The unresolved absolute path is the fallback when even no ancestor can be
// resolved. That is effectively unreachable for a real data dir, and it errs
// toward refusing to share a lock rather than sharing one wrongly.
func importLockKey(dataDir string) string {
	abs, err := filepath.Abs(dataDir)
	if err != nil {
		return dataDir
	}
	abs = filepath.Clean(abs)
	existing := abs
	for {
		if resolved, err := filepath.EvalSymlinks(existing); err == nil {
			tail, err := filepath.Rel(existing, abs)
			if err != nil {
				break
			}
			if tail == "." {
				return resolved
			}
			return filepath.Join(resolved, tail)
		}
		parent := filepath.Dir(existing)
		if parent == existing {
			break
		}
		existing = parent
	}
	return abs
}

// acquireImportLock returns the unlock function once the import may proceed.
// A waiting caller reports progress before blocking, so a queued import looks
// like a queue rather than a hang, and gives up when the caller goes away
// instead of running an import nobody is waiting for.
func (i *Importer) acquireImportLock(ctx context.Context, opts Options) (func(), error) {
	lock := importLock(i.DataDir)
	select {
	case lock <- struct{}{}:
		return func() { <-lock }, nil
	default:
	}
	if err := reportImportProgress(opts, ImportProgressEvent{Type: "status", Stage: "waiting_for_import_lock", Message: "Waiting for another import to finish"}); err != nil {
		return nil, err
	}
	select {
	case lock <- struct{}{}:
		return func() { <-lock }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type Options struct {
	ServiceID string                          `json:"service_id"`
	Name      string                          `json:"name"`
	Source    string                          `json:"source"`
	Offline   bool                            `json:"offline"`
	Reinstall bool                            `json:"reinstall"`
	Build     string                          `json:"build"`
	Recursive bool                            `json:"recursive"`
	DryRun    bool                            `json:"dry_run"`
	Upload    *UploadedSource                 `json:"-"`
	Progress  func(ImportProgressEvent) error `json:"-"`
}

type UploadKind string

const (
	UploadKindDirectory UploadKind = "directory"
	UploadKindArchive   UploadKind = "archive"
	UploadKindNPMLocal  UploadKind = "npm-local"
)

type UploadedSource struct {
	Kind          UploadKind
	Path          string
	DisplaySource string
}

type Result struct {
	Service  domain.Service
	Manifest domain.ServiceManifest
	// DryRun reports that Service is a preview and nothing was committed.
	DryRun bool
	// Update is only meaningful for dry runs: it reports that Service already
	// exists in the store and a real import would replace it.
	Update bool
	// Existing is the currently stored service that a real import would
	// replace, and is only set for dry runs. Callers use it to check that the
	// baseline they confirmed is still deployed (compare PackageSHA256 or
	// DescriptorSHA256) before applying the import.
	Existing *domain.Service
}

type RecursiveResult struct {
	Services           []domain.Service
	ServiceCount       int
	Manifests          map[string]domain.ServiceManifest
	RestartedInstances map[string][]string
	RestartErrors      map[string][]string
	// DryRun reports that Services are previews and nothing was committed.
	DryRun bool
	// Existing lists the discovered service ids that a real import would
	// replace. It is only populated for dry runs.
	Existing []string
}

type ImportProgressEvent struct {
	Type               string           `json:"type"`
	Stage              string           `json:"stage,omitempty"`
	Message            string           `json:"message,omitempty"`
	ServiceID          string           `json:"service_id,omitempty"`
	Current            int              `json:"current,omitempty"`
	Total              int              `json:"total,omitempty"`
	Service            *domain.Service  `json:"service,omitempty"`
	Services           []domain.Service `json:"services,omitempty"`
	RestartedInstances any              `json:"restarted_instances,omitempty"`
	RestartErrors      any              `json:"restart_errors,omitempty"`
	Status             string           `json:"status,omitempty"`
	Error              string           `json:"error,omitempty"`
	// The dry run fields are `any` so a dry run can report false and empty
	// values explicitly while plain imports keep them out of the event.
	DryRun           any `json:"dry_run,omitempty"`
	Update           any `json:"update,omitempty"`
	ExistingService  any `json:"existing_service,omitempty"`
	ExistingServices any `json:"existing_service_ids,omitempty"`
	// WouldRestartInstances lists the instances a real import would restart. It
	// is set for dry runs only, so a preview answers "what will this cost me"
	// instead of leaving an empty restarted_instances to be misread.
	WouldRestartInstances any `json:"would_restart_instances,omitempty"`
}

type preparedSource struct {
	ArtifactPath          string
	PackageDir            string
	PackageSHA256         string
	PackageSource         string
	PackageVersion        string
	ServiceRoot           string
	BuildAllowed          bool
	RuntimeNodeModulesDir string
}

type preparedService struct {
	ServiceRoot    string
	ServiceRootDir string
	Manifest       domain.ServiceManifest
	NodeEntry      string
	RuntimeMode    domain.RuntimeMode
}

type compiledServiceDescriptor struct {
	Path   string
	Result descriptors.CompileResult
}

type recursiveServiceCandidate struct {
	ServiceID  string
	Prepared   preparedSource
	Service    preparedService
	Descriptor compiledServiceDescriptor
}

type BuildPolicy string

const (
	BuildAuto   BuildPolicy = "auto"
	BuildAlways BuildPolicy = "always"
	BuildNever  BuildPolicy = "never"
)

func (i *Importer) Import(ctx context.Context, opts Options) (Result, error) {
	if i.Store == nil {
		return Result{}, errors.New("store is required")
	}
	if err := domain.ValidateID("service", opts.ServiceID); err != nil {
		return Result{}, err
	}
	if opts.Source == "" {
		return Result{}, errors.New("service package source is required")
	}
	unlock, err := i.acquireImportLock(ctx, opts)
	if err != nil {
		return Result{}, err
	}
	defer unlock()
	serviceDir := filepath.Join(i.DataDir, "artifacts", "services", opts.ServiceID)
	staging := filepath.Join(i.DataDir, "artifacts", "services", stagingDirPrefix+opts.ServiceID)
	if err := os.RemoveAll(staging); err != nil {
		return Result{}, err
	}
	if err := os.MkdirAll(staging, 0o755); err != nil {
		return Result{}, err
	}
	defer os.RemoveAll(staging)

	if err := reportImportProgress(opts, ImportProgressEvent{Type: "status", Stage: "prepare_source", Message: "Preparing service package", ServiceID: opts.ServiceID}); err != nil {
		return Result{}, err
	}
	prepared, err := i.prepareSource(ctx, opts, staging)
	if err != nil {
		return Result{}, err
	}
	policy, err := parseBuildPolicy(opts.Build)
	if err != nil {
		return Result{}, err
	}
	if err := reportImportProgress(opts, ImportProgressEvent{Type: "status", Stage: "build_package", Message: "Building service package", ServiceID: opts.ServiceID}); err != nil {
		return Result{}, err
	}
	if prepared, err = buildSourcePackage(ctx, prepared, staging, policy, opts.Offline); err != nil {
		return Result{}, err
	}
	if err := reportImportProgress(opts, ImportProgressEvent{Type: "status", Stage: "validate_manifest", Message: "Validating service manifest", ServiceID: opts.ServiceID}); err != nil {
		return Result{}, err
	}
	service, err := validatePreparedService(prepared)
	if err != nil {
		return Result{}, err
	}
	var runtimeTree preparedRuntime
	if !opts.DryRun {
		if err := reportImportProgress(opts, ImportProgressEvent{Type: "status", Stage: "prepare_runtime", Message: "Installing runtime dependencies", ServiceID: opts.ServiceID}); err != nil {
			return Result{}, err
		}
		if runtimeTree, err = prepareServiceRuntime(ctx, i.DataDir, prepared, staging, opts); err != nil {
			return Result{}, err
		}
	}
	if err := reportImportProgress(opts, ImportProgressEvent{Type: "status", Stage: "compile_descriptor", Message: "Compiling service descriptor", ServiceID: opts.ServiceID}); err != nil {
		return Result{}, err
	}
	descriptor, err := compileServiceDescriptor(staging, service)
	if err != nil {
		return Result{}, err
	}
	commitDir := ""
	finalPackageDir := prepared.PackageDir
	if !opts.DryRun {
		if commitDir, finalPackageDir, err = stageServiceCommit(prepared, runtimeTree, descriptor, staging); err != nil {
			return Result{}, err
		}
	}
	svc, err := i.buildImportedService(ctx, opts, prepared, service, descriptor.Result, serviceDir, finalPackageDir)
	if err != nil {
		return Result{}, err
	}
	if opts.DryRun {
		existing, err := i.existingService(ctx, opts.ServiceID)
		if err != nil {
			return Result{}, err
		}
		if err := reportImportProgress(opts, ImportProgressEvent{Type: "status", Stage: "preview", Message: "Dry run: previewing service package", ServiceID: opts.ServiceID}); err != nil {
			return Result{}, err
		}
		return Result{Service: svc, Manifest: service.Manifest, DryRun: true, Update: existing != nil, Existing: existing}, nil
	}
	if err := reportImportProgress(opts, ImportProgressEvent{Type: "status", Stage: "commit_service", Message: "Committing service", ServiceID: opts.ServiceID}); err != nil {
		return Result{}, err
	}
	stored, err := i.commitImportedService(ctx, svc, serviceDir, commitDir)
	if err != nil {
		return Result{}, err
	}
	return Result{Service: stored, Manifest: service.Manifest}, nil
}

// existingService returns the stored service, or nil when none is imported yet.
func (i *Importer) existingService(ctx context.Context, serviceID string) (*domain.Service, error) {
	svc, err := i.Store.GetService(ctx, serviceID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("check service %s: %w", serviceID, err)
	}
	return &svc, nil
}

func reportImportProgress(opts Options, event ImportProgressEvent) error {
	if opts.Progress == nil {
		return nil
	}
	return opts.Progress(event)
}

func validatePreparedService(prepared preparedSource) (preparedService, error) {
	serviceRootDir := filepath.Join(prepared.PackageDir, filepath.FromSlash(prepared.ServiceRoot))
	manifest, err := readManifest(serviceRootDir)
	if err != nil {
		return preparedService{}, err
	}
	entry, err := inferPackageBinForService(prepared.PackageDir, manifest.Name)
	if err != nil {
		return preparedService{}, err
	}
	runtimeMode, err := domain.ManifestRuntimeMode(manifest)
	if err != nil {
		return preparedService{}, err
	}
	return preparedService{
		ServiceRoot:    prepared.ServiceRoot,
		ServiceRootDir: serviceRootDir,
		Manifest:       manifest,
		NodeEntry:      entry,
		RuntimeMode:    runtimeMode,
	}, nil
}

// prepareServiceRuntime materializes the runtime tree for one import run.
//
// When the tree is shareable it is published to the content-addressed store
// and every service directory links to it; otherwise it stays in staging and
// is copied per service as before. See shared_tree.go.
func prepareServiceRuntime(ctx context.Context, dataDir string, prepared preparedSource, staging string, opts Options) (preparedRuntime, error) {
	if !sharingEligible(prepared, opts) {
		buildDir := filepath.Join(staging, "runtime")
		if err := buildRuntimeTree(ctx, prepared, buildDir, opts); err != nil {
			return preparedRuntime{}, err
		}
		return preparedRuntime{StagingDir: buildDir}, nil
	}
	storeDir := sharedTreesDir(dataDir)
	key, err := runtimeTreeKey(prepared, opts)
	if err != nil {
		return preparedRuntime{}, err
	}
	// A tree already published under this key is byte-identical to the one we
	// would build, so skip the build entirely. This is where a re-import saves
	// its time: no copy and no npm install beyond the source preparation the
	// caller has already done.
	if existing, ok := existingSharedTree(storeDir, key); ok {
		return preparedRuntime{SharedDir: existing}, nil
	}
	buildDir := filepath.Join(staging, "runtime-shared")
	if err := buildRuntimeTree(ctx, prepared, buildDir, opts); err != nil {
		return preparedRuntime{}, err
	}
	shared, err := publishSharedTree(buildDir, storeDir, key)
	if err != nil {
		return preparedRuntime{}, err
	}
	return preparedRuntime{SharedDir: shared}, nil
}

func compileServiceDescriptor(staging string, service preparedService) (compiledServiceDescriptor, error) {
	descriptorPath := filepath.Join(staging, descriptorFileName)
	return compileServiceDescriptorAt(descriptorPath, service)
}

func compileServiceDescriptorAt(descriptorPath string, service preparedService) (compiledServiceDescriptor, error) {
	compiled, err := descriptors.Compile(descriptors.CompileRequest{
		PackageDir:     service.ServiceRootDir,
		ProtoRoots:     service.Manifest.Proto.Roots,
		ProtoFiles:     service.Manifest.Proto.Files,
		DescriptorPath: descriptorPath,
	})
	if err != nil {
		return compiledServiceDescriptor{}, err
	}
	return compiledServiceDescriptor{Path: descriptorPath, Result: compiled}, nil
}

// stageServiceCommit assembles one service directory in staging, ready to be
// renamed into place.
//
// The package tree and the runtime tree are byte-identical across every
// service in a recursive import, so they are linked rather than copied when a
// shared tree is available. descriptor.protoset is the only genuinely
// per-service content, and it is still copied.
func stageServiceCommit(prepared preparedSource, runtimeTree preparedRuntime, descriptor compiledServiceDescriptor, staging string) (string, string, error) {
	commitDir := filepath.Join(staging, "service")
	finalPackageDir := filepath.Join(commitDir, "package")
	finalRuntimeDir := filepath.Join(commitDir, "runtime")
	finalDescriptor := filepath.Join(commitDir, descriptorFileName)
	finalArtifact := filepath.Join(commitDir, filepath.Base(prepared.ArtifactPath))
	if err := os.RemoveAll(commitDir); err != nil {
		return "", "", err
	}
	if err := os.MkdirAll(commitDir, 0o755); err != nil {
		return "", "", err
	}
	if err := copyFile(prepared.ArtifactPath, finalArtifact, 0o644); err != nil {
		return "", "", err
	}
	if runtimeTree.SharedDir != "" {
		// One tree serves as both the package tree and the runtime tree: the
		// runtime is the package plus installed dependencies, so a second
		// shared tree would duplicate it again.
		//
		// Both entries point at the same tree. When the platform cannot
		// symlink, the first entry falls back to a full copy and the second
		// reuses that copy rather than paying for another one.
		if err := linkSharedTree(finalPackageDir, runtimeTree.SharedDir); err != nil {
			return "", "", err
		}
		if pathIsSymlink(finalRuntimeDir) || pathIsSymlink(finalPackageDir) {
			if err := linkSharedTree(finalRuntimeDir, runtimeTree.SharedDir); err != nil {
				return "", "", err
			}
		} else {
			// The first entry could only be a real directory through the
			// fallback copy, so reuse it instead of copying the tree again.
			if err := os.Rename(finalPackageDir, finalRuntimeDir); err != nil {
				return "", "", err
			}
			if err := copyDir(runtimeTree.SharedDir, finalPackageDir); err != nil {
				return "", "", err
			}
		}
	} else {
		if err := copyDir(prepared.PackageDir, finalPackageDir); err != nil {
			return "", "", err
		}
		if err := copyDir(runtimeTree.StagingDir, finalRuntimeDir); err != nil {
			return "", "", err
		}
	}
	if err := copyFile(descriptor.Path, finalDescriptor, 0o644); err != nil {
		return "", "", err
	}
	return commitDir, finalPackageDir, nil
}

func (i *Importer) buildImportedService(ctx context.Context, opts Options, prepared preparedSource, service preparedService, compiled descriptors.CompileResult, serviceDir, finalPackageDir string) (domain.Service, error) {
	serviceName, err := i.importServiceName(ctx, opts, service.Manifest)
	if err != nil {
		return domain.Service{}, err
	}
	configSchemaPath := ""
	serviceRootPath := filepath.FromSlash(service.ServiceRoot)
	if service.Manifest.ConfigSchema != "" {
		if err := validatePackageFile(filepath.Join(finalPackageDir, serviceRootPath), service.Manifest.ConfigSchema, "configSchema"); err != nil {
			return domain.Service{}, err
		}
		configSchemaPath = filepath.Join(serviceDir, "package", serviceRootPath, service.Manifest.ConfigSchema)
	}
	secretSchemaPath := ""
	if service.Manifest.SecretSchema != "" {
		if err := validatePackageFile(filepath.Join(finalPackageDir, serviceRootPath), service.Manifest.SecretSchema, "secretSchema"); err != nil {
			return domain.Service{}, err
		}
		secretSchemaPath = filepath.Join(serviceDir, "package", serviceRootPath, service.Manifest.SecretSchema)
	}
	finalStoredArtifact := filepath.Join(serviceDir, filepath.Base(prepared.ArtifactPath))
	finalStoredDescriptor := filepath.Join(serviceDir, descriptorFileName)
	svc := domain.Service{
		ID:                  opts.ServiceID,
		Name:                serviceName,
		PackageSource:       prepared.PackageSource,
		PackageArtifactPath: finalStoredArtifact,
		PackageSHA256:       prepared.PackageSHA256,
		PackageVersion:      prepared.PackageVersion,
		DescriptorPath:      finalStoredDescriptor,
		DescriptorSHA256:    compiled.DescriptorSHA256,
		DescriptorVersion:   compiled.DescriptorVersion,
		Methods:             compiled.Methods,
		NodeEntry:           service.NodeEntry,
		ServiceRoot:         service.ServiceRoot,
		RuntimeMode:         service.RuntimeMode,
		ConfigSchemaPath:    configSchemaPath,
		SecretSchemaPath:    secretSchemaPath,
	}
	return svc, nil
}

func (i *Importer) commitImportedService(ctx context.Context, svc domain.Service, serviceDir, commitDir string) (domain.Service, error) {
	rollback, cleanup, err := replaceServiceDir(serviceDir, commitDir)
	if err != nil {
		return domain.Service{}, err
	}
	if err := i.Store.UpsertService(ctx, svc); err != nil {
		_ = rollback()
		return domain.Service{}, err
	}
	if err := cleanup(); err != nil {
		return domain.Service{}, err
	}
	stored, err := i.Store.GetService(ctx, svc.ID)
	if err != nil {
		return domain.Service{}, err
	}
	return stored, nil
}

func (i *Importer) ImportRecursive(ctx context.Context, opts Options) (RecursiveResult, error) {
	if i.Store == nil {
		return RecursiveResult{}, errors.New("store is required")
	}
	if opts.Source == "" {
		return RecursiveResult{}, errors.New("service package source is required")
	}
	if opts.ServiceID != "" {
		return RecursiveResult{}, errors.New("service_id cannot be used with recursive import")
	}
	if opts.Name != "" {
		return RecursiveResult{}, errors.New("name cannot be used with recursive import")
	}
	baseSource, _, err := splitSourceServiceRoot(opts.Source)
	if err != nil {
		return RecursiveResult{}, err
	}
	unlock, err := i.acquireImportLock(ctx, opts)
	if err != nil {
		return RecursiveResult{}, err
	}
	defer unlock()
	staging := filepath.Join(i.DataDir, "artifacts", "services", stagingDirPrefix+"recursive-import")
	if err := os.RemoveAll(staging); err != nil {
		return RecursiveResult{}, err
	}
	if err := os.MkdirAll(staging, 0o755); err != nil {
		return RecursiveResult{}, err
	}
	defer os.RemoveAll(staging)

	if err := reportImportProgress(opts, ImportProgressEvent{Type: "status", Stage: "prepare_source", Message: "Preparing service package"}); err != nil {
		return RecursiveResult{}, err
	}
	prepared, err := i.prepareSource(ctx, opts, staging)
	if err != nil {
		return RecursiveResult{}, err
	}
	policy, err := parseBuildPolicy(opts.Build)
	if err != nil {
		return RecursiveResult{}, err
	}
	if err := reportImportProgress(opts, ImportProgressEvent{Type: "status", Stage: "build_package", Message: "Building service package"}); err != nil {
		return RecursiveResult{}, err
	}
	if prepared, err = buildSourcePackage(ctx, prepared, staging, policy, opts.Offline); err != nil {
		return RecursiveResult{}, err
	}
	basePackageSource := recursiveBasePackageSource(opts.Source, baseSource)
	var runtimeTree preparedRuntime
	if !opts.DryRun {
		if err := reportImportProgress(opts, ImportProgressEvent{Type: "status", Stage: "prepare_runtime", Message: "Installing runtime dependencies"}); err != nil {
			return RecursiveResult{}, err
		}
		if runtimeTree, err = prepareServiceRuntime(ctx, i.DataDir, prepared, staging, opts); err != nil {
			return RecursiveResult{}, err
		}
	}
	serviceRoots, err := discoverServiceRoots(prepared.PackageDir, prepared.ServiceRoot)
	if err != nil {
		return RecursiveResult{}, err
	}
	candidates := make([]recursiveServiceCandidate, 0, len(serviceRoots))
	manifests := make(map[string]domain.ServiceManifest, len(serviceRoots))
	seen := make(map[string]string, len(serviceRoots))
	descriptorDir := filepath.Join(staging, "descriptors")
	for idx, serviceRoot := range serviceRoots {
		current := idx + 1
		servicePrepared := prepared
		servicePrepared.ServiceRoot = serviceRoot
		servicePrepared.PackageSource = sourceWithServiceRootForPackage(basePackageSource, serviceRoot)
		if err := reportImportProgress(opts, ImportProgressEvent{Type: "status", Stage: "validate_manifest", Message: "Validating service manifest", Current: current, Total: len(serviceRoots)}); err != nil {
			return RecursiveResult{}, err
		}
		service, err := validatePreparedService(servicePrepared)
		if err != nil {
			return RecursiveResult{}, fmt.Errorf("validate service %s: %w", serviceRoot, err)
		}
		serviceID := service.Manifest.Name
		if err := domain.ValidateID("service", serviceID); err != nil {
			return RecursiveResult{}, fmt.Errorf("validate service %s id %q: %w", serviceRoot, serviceID, err)
		}
		if previousRoot := seen[serviceID]; previousRoot != "" {
			return RecursiveResult{}, fmt.Errorf("duplicate service id %q in %s and %s", serviceID, previousRoot, serviceRoot)
		}
		seen[serviceID] = serviceRoot
		if err := validateServiceSchemas(prepared.PackageDir, service); err != nil {
			return RecursiveResult{}, fmt.Errorf("validate service %s schemas: %w", serviceRoot, err)
		}
		descriptorPath := filepath.Join(descriptorDir, fmt.Sprintf("%03d-%s.protoset", idx, serviceID))
		if err := reportImportProgress(opts, ImportProgressEvent{Type: "status", Stage: "compile_descriptor", Message: "Compiling service descriptor", ServiceID: serviceID, Current: current, Total: len(serviceRoots)}); err != nil {
			return RecursiveResult{}, err
		}
		descriptor, err := compileServiceDescriptorAt(descriptorPath, service)
		if err != nil {
			return RecursiveResult{}, fmt.Errorf("compile service %s descriptor: %w", serviceRoot, err)
		}
		candidates = append(candidates, recursiveServiceCandidate{
			ServiceID:  serviceID,
			Prepared:   servicePrepared,
			Service:    service,
			Descriptor: descriptor,
		})
		manifests[serviceID] = service.Manifest
	}

	result := RecursiveResult{
		Services:           make([]domain.Service, 0, len(candidates)),
		ServiceCount:       len(candidates),
		Manifests:          manifests,
		RestartedInstances: map[string][]string{},
		RestartErrors:      map[string][]string{},
		DryRun:             opts.DryRun,
		Existing:           []string{},
	}
	for idx, candidate := range candidates {
		current := idx + 1
		serviceDir := filepath.Join(i.DataDir, "artifacts", "services", candidate.ServiceID)
		commitDir := ""
		finalPackageDir := candidate.Prepared.PackageDir
		if !opts.DryRun {
			stagedCommitDir, stagedPackageDir, err := stageServiceCommit(candidate.Prepared, runtimeTree, candidate.Descriptor, staging)
			if err != nil {
				return result, fmt.Errorf("stage service %s: %w", candidate.ServiceID, err)
			}
			commitDir, finalPackageDir = stagedCommitDir, stagedPackageDir
		}
		serviceOpts := opts
		serviceOpts.ServiceID = candidate.ServiceID
		svc, err := i.buildImportedService(ctx, serviceOpts, candidate.Prepared, candidate.Service, candidate.Descriptor.Result, serviceDir, finalPackageDir)
		if err != nil {
			return result, fmt.Errorf("build service %s: %w", candidate.ServiceID, err)
		}
		if opts.DryRun {
			existing, err := i.existingService(ctx, candidate.ServiceID)
			if err != nil {
				return result, err
			}
			if existing != nil {
				result.Existing = append(result.Existing, candidate.ServiceID)
			}
			if err := reportImportProgress(opts, ImportProgressEvent{Type: "status", Stage: "preview", Message: "Dry run: previewing service package", ServiceID: candidate.ServiceID, Current: current, Total: len(candidates)}); err != nil {
				return result, err
			}
			result.Services = append(result.Services, svc)
			continue
		}
		if err := reportImportProgress(opts, ImportProgressEvent{Type: "status", Stage: "commit_service", Message: "Committing service", ServiceID: candidate.ServiceID, Current: current, Total: len(candidates)}); err != nil {
			return result, err
		}
		stored, err := i.commitImportedService(ctx, svc, serviceDir, commitDir)
		if err != nil {
			return result, fmt.Errorf("commit service %s: %w", candidate.ServiceID, err)
		}
		result.Services = append(result.Services, stored)
	}
	return result, nil
}

func validateServiceSchemas(packageDir string, service preparedService) error {
	serviceRootDir := filepath.Join(packageDir, filepath.FromSlash(service.ServiceRoot))
	if service.Manifest.ConfigSchema != "" {
		if err := validatePackageFile(serviceRootDir, service.Manifest.ConfigSchema, "configSchema"); err != nil {
			return err
		}
	}
	if service.Manifest.SecretSchema != "" {
		if err := validatePackageFile(serviceRootDir, service.Manifest.SecretSchema, "secretSchema"); err != nil {
			return err
		}
	}
	return nil
}

func replaceLocalExampleSDK(runtimeDir string) error {
	raw, err := os.ReadFile(filepath.Join(runtimeDir, "package.json"))
	if err != nil {
		return err
	}
	var pkg struct {
		Name         string            `json:"name"`
		Dependencies map[string]string `json:"dependencies"`
	}
	if err := json.Unmarshal(raw, &pkg); err != nil {
		return err
	}
	if !localExamplePackageNames[pkg.Name] {
		return nil
	}
	if _, ok := pkg.Dependencies["@chaitin-ai/octobus-sdk"]; !ok {
		return nil
	}
	repoRoot, err := findRepoRootForLocalSDK(runtimeDir)
	if err != nil {
		return err
	}
	sdkDir := filepath.Join(repoRoot, "sdk")
	sdkCLI := filepath.Join(sdkDir, "dist", "cli.js")
	if _, err := os.Stat(sdkCLI); err != nil {
		return fmt.Errorf("local SDK build output missing at %s; run task sdk:build before importing local examples: %w", sdkCLI, err)
	}
	target := filepath.Join(runtimeDir, "node_modules", "@chaitin-ai", "octobus-sdk")
	if err := os.RemoveAll(target); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	return copyDir(sdkDir, target)
}

var localExamplePackageNames = map[string]bool{
	"octobus-calculator-js":           true,
	"octobus-calculator-on-demand-js": true,
	"octobus-streaming-js":            true,
}

func findRepoRootForLocalSDK(start string) (string, error) {
	if cwd, err := os.Getwd(); err == nil {
		if root, err := findRepoRootFrom(cwd); err == nil {
			return root, nil
		}
	}
	return findRepoRootFrom(start)
}

func findRepoRootFrom(start string) (string, error) {
	dir, err := filepath.Abs(start)
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			if _, err := os.Stat(filepath.Join(dir, "sdk", "package.json")); err == nil {
				return dir, nil
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("repo root with sdk package not found")
		}
		dir = parent
	}
}

func (i *Importer) importServiceName(ctx context.Context, opts Options, manifest domain.ServiceManifest) (string, error) {
	if opts.Name != "" {
		return opts.Name, nil
	}
	existing, err := i.Store.GetService(ctx, opts.ServiceID)
	if err == nil {
		return existing.Name, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if manifest.DisplayName != "" {
		return manifest.DisplayName, nil
	}
	return manifest.Name, nil
}

func (i *Importer) prepareSource(ctx context.Context, opts Options, staging string) (preparedSource, error) {
	if opts.Upload != nil {
		return prepareUploadedSource(opts, staging)
	}
	source, serviceRoot, err := splitSourceServiceRoot(opts.Source)
	if err != nil {
		return preparedSource{}, err
	}
	switch classifySource(opts.Source) {
	case sourceNPM:
		prepared, err := i.packNPM(ctx, strings.TrimPrefix(source, "npm:"), staging)
		if err != nil {
			return preparedSource{}, err
		}
		prepared.PackageSource = sourceWithServiceRoot(prepared.PackageSource, serviceRoot)
		prepared.ServiceRoot = serviceRoot
		return prepared, nil
	case sourceRemoteArchive:
		return prepareRemoteArchiveSource(ctx, source, serviceRoot, staging)
	case sourceHTTPSGit:
		return i.prepareGitSource(ctx, opts.Source, staging)
	case sourceUnsupportedGit:
		_, err := parseGitSource(opts.Source)
		if err != nil {
			return preparedSource{}, err
		}
		return preparedSource{}, fmt.Errorf("unsupported Git source %q", opts.Source)
	}
	info, err := os.Stat(source)
	if err != nil {
		return preparedSource{}, err
	}
	var artifactPath, packageDir string
	if info.IsDir() {
		artifactPath = filepath.Join(staging, "package.tgz")
		if err := tarGzDir(source, artifactPath); err != nil {
			return preparedSource{}, err
		}
		packageDir = filepath.Join(staging, "package")
		if err := copyDir(source, packageDir); err != nil {
			return preparedSource{}, err
		}
	} else {
		ext := strings.ToLower(filepath.Ext(source))
		name := "package" + ext
		if strings.HasSuffix(strings.ToLower(source), ".tgz") || strings.HasSuffix(strings.ToLower(source), ".tar.gz") {
			name = "package.tgz"
		}
		artifactPath = filepath.Join(staging, name)
		if err := copyFile(source, artifactPath, 0o644); err != nil {
			return preparedSource{}, err
		}
		packageDir = filepath.Join(staging, "package")
		if strings.HasSuffix(name, ".zip") {
			err = unzip(artifactPath, packageDir)
		} else {
			err = untarGz(artifactPath, packageDir)
		}
		if err != nil {
			return preparedSource{}, err
		}
		packageDir = normalizePackageDir(packageDir)
	}
	b, err := os.ReadFile(artifactPath)
	if err != nil {
		return preparedSource{}, err
	}
	return preparedSource{ArtifactPath: artifactPath, PackageDir: packageDir, PackageSHA256: domain.HashBytes(b), PackageSource: sourceWithServiceRoot(source, serviceRoot), ServiceRoot: serviceRoot, BuildAllowed: info.IsDir()}, nil
}

func prepareUploadedSource(opts Options, staging string) (preparedSource, error) {
	source, serviceRoot, err := splitSourceServiceRoot(opts.Source)
	if err != nil {
		return preparedSource{}, err
	}
	if !strings.HasPrefix(source, "client-upload:") {
		return preparedSource{}, errors.New("uploaded package source must start with client-upload:")
	}
	if opts.Upload.Path == "" {
		return preparedSource{}, errors.New("uploaded package path is required")
	}
	switch opts.Upload.Kind {
	case UploadKindDirectory:
		return prepareUploadedDirectorySource(opts.Upload.Path, source, serviceRoot, staging)
	case UploadKindArchive:
		return prepareUploadedArchiveSource(opts.Upload.Path, source, serviceRoot, staging)
	case UploadKindNPMLocal:
		if uploadedSourceHasArchiveSuffix(source) {
			return prepareUploadedArchiveSource(opts.Upload.Path, source, serviceRoot, staging)
		}
		return prepareUploadedDirectorySource(opts.Upload.Path, source, serviceRoot, staging)
	default:
		return preparedSource{}, fmt.Errorf("unsupported uploaded source kind %q", opts.Upload.Kind)
	}
}

func prepareUploadedDirectorySource(uploadPath, source, serviceRoot, staging string) (preparedSource, error) {
	artifactPath := filepath.Join(staging, "package.tgz")
	if err := copyFile(uploadPath, artifactPath, 0o644); err != nil {
		return preparedSource{}, err
	}
	packageDir := filepath.Join(staging, "package")
	if err := untarGz(artifactPath, staging); err != nil {
		return preparedSource{}, err
	}
	if info, err := os.Stat(packageDir); err != nil {
		return preparedSource{}, fmt.Errorf("uploaded directory package root missing: %w", err)
	} else if !info.IsDir() {
		return preparedSource{}, fmt.Errorf("uploaded directory package root %q is not a directory", filepath.Base(packageDir))
	}
	sha, err := hashFile(artifactPath)
	if err != nil {
		return preparedSource{}, err
	}
	return preparedSource{
		ArtifactPath:  artifactPath,
		PackageDir:    packageDir,
		PackageSHA256: sha,
		PackageSource: sourceWithServiceRoot(source, serviceRoot),
		ServiceRoot:   serviceRoot,
		BuildAllowed:  true,
	}, nil
}

func prepareUploadedArchiveSource(uploadPath, source, serviceRoot, staging string) (preparedSource, error) {
	artifactName, err := uploadedArchiveArtifactName(source)
	if err != nil {
		return preparedSource{}, err
	}
	artifactPath := filepath.Join(staging, artifactName)
	if err := copyFile(uploadPath, artifactPath, 0o644); err != nil {
		return preparedSource{}, err
	}
	packageDir := filepath.Join(staging, "package")
	if strings.HasSuffix(artifactName, ".zip") {
		err = unzip(artifactPath, packageDir)
	} else {
		err = untarGz(artifactPath, packageDir)
	}
	if err != nil {
		return preparedSource{}, err
	}
	packageDir = normalizePackageDir(packageDir)
	sha, err := hashFile(artifactPath)
	if err != nil {
		return preparedSource{}, err
	}
	return preparedSource{
		ArtifactPath:  artifactPath,
		PackageDir:    packageDir,
		PackageSHA256: sha,
		PackageSource: sourceWithServiceRoot(source, serviceRoot),
		ServiceRoot:   serviceRoot,
		BuildAllowed:  false,
	}, nil
}

func uploadedArchiveArtifactName(source string) (string, error) {
	lower := strings.ToLower(source)
	if strings.HasSuffix(lower, ".zip") {
		return "package.zip", nil
	}
	if strings.HasSuffix(lower, ".tgz") || strings.HasSuffix(lower, ".tar.gz") {
		return "package.tgz", nil
	}
	return "", fmt.Errorf("unsupported uploaded archive source %q: must end with .tgz, .tar.gz, or .zip", source)
}

func uploadedSourceHasArchiveSuffix(source string) bool {
	_, err := uploadedArchiveArtifactName(source)
	return err == nil
}

func hashFile(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return domain.HashBytes(b), nil
}

func prepareRemoteArchiveSource(ctx context.Context, source, serviceRoot, staging string) (preparedSource, error) {
	artifactName, err := remoteArchiveArtifactName(source)
	if err != nil {
		return preparedSource{}, err
	}
	artifactPath := filepath.Join(staging, artifactName)
	if err := downloadRemoteArchive(ctx, source, artifactPath); err != nil {
		return preparedSource{}, err
	}
	packageDir := filepath.Join(staging, "package")
	if strings.HasSuffix(artifactName, ".zip") {
		err = unzip(artifactPath, packageDir)
	} else {
		err = untarGz(artifactPath, packageDir)
	}
	if err != nil {
		return preparedSource{}, err
	}
	packageDir = normalizePackageDir(packageDir)
	b, err := os.ReadFile(artifactPath)
	if err != nil {
		return preparedSource{}, err
	}
	return preparedSource{
		ArtifactPath:  artifactPath,
		PackageDir:    packageDir,
		PackageSHA256: domain.HashBytes(b),
		PackageSource: sourceWithServiceRoot(redactedRemoteArchiveSource(source), serviceRoot),
		ServiceRoot:   serviceRoot,
		BuildAllowed:  false,
	}, nil
}

func remoteArchiveArtifactName(source string) (string, error) {
	u, err := url.Parse(source)
	if err != nil {
		return "", fmt.Errorf("invalid remote package source %q: %w", redactedRemoteArchiveSource(source), err)
	}
	path := strings.ToLower(u.Path)
	if strings.HasSuffix(path, ".zip") {
		return "package.zip", nil
	}
	if strings.HasSuffix(path, ".tgz") || strings.HasSuffix(path, ".tar.gz") {
		return "package.tgz", nil
	}
	return "", fmt.Errorf("unsupported remote package source %q: must end with .tgz, .tar.gz, or .zip", redactedRemoteArchiveSource(source))
}

func downloadRemoteArchive(ctx context.Context, source, artifactPath string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
	if err != nil {
		return fmt.Errorf("download remote package %q: %w", redactedRemoteArchiveSource(source), err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("download remote package %q: %w", redactedRemoteArchiveSource(source), err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("download remote package %q: HTTP %d", redactedRemoteArchiveSource(source), resp.StatusCode)
	}
	if err := os.MkdirAll(filepath.Dir(artifactPath), 0o755); err != nil {
		return err
	}
	out, err := os.OpenFile(artifactPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, resp.Body)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

func redactedRemoteArchiveSource(source string) string {
	u, err := url.Parse(source)
	if err != nil {
		return "<invalid remote package source>"
	}
	u.User = nil
	u.RawQuery = ""
	u.ForceQuery = false
	u.Fragment = ""
	return u.String()
}

func splitSourceServiceRoot(raw string) (string, string, error) {
	if strings.Contains(raw, "://") {
		return raw, ".", nil
	}
	source, serviceRoot, ok := strings.Cut(raw, "//")
	if !ok {
		return raw, ".", nil
	}
	clean, err := cleanServiceRoot(serviceRoot)
	if err != nil {
		return "", "", err
	}
	if source == "" {
		return "", "", errors.New("service package source is required")
	}
	return source, clean, nil
}

func cleanServiceRoot(serviceRoot string) (string, error) {
	if err := domain.ValidatePackageRelativePath("service dir", serviceRoot); err != nil {
		return "", err
	}
	for _, part := range strings.Split(filepath.ToSlash(serviceRoot), "/") {
		if part == ".." {
			return "", errors.New("service dir must not contain ..")
		}
	}
	return filepath.ToSlash(filepath.Clean(serviceRoot)), nil
}

func sourceWithServiceRoot(source, serviceRoot string) string {
	if serviceRoot == "" || serviceRoot == "." {
		return source
	}
	return source + "//" + serviceRoot
}

func recursiveBasePackageSource(rawSource, fallbackBase string) string {
	if classifySource(rawSource) != sourceHTTPSGit {
		return fallbackBase
	}
	src, err := parseGitSource(rawSource)
	if err != nil {
		return fallbackBase
	}
	redacted := src.Redacted
	if src.Subdir == "" {
		return redacted
	}
	ref, withoutRef := splitGitRef(redacted)
	withoutRef = strings.TrimSuffix(withoutRef, "//"+src.Subdir)
	if ref == "" {
		return withoutRef
	}
	return withoutRef + "@" + ref
}

func sourceWithServiceRootForPackage(source, serviceRoot string) string {
	if serviceRoot == "" || serviceRoot == "." {
		return source
	}
	if classifySource(source) == sourceHTTPSGit {
		ref, withoutRef := splitGitRef(source)
		withRoot := withoutRef + "//" + serviceRoot
		if ref == "" {
			return withRoot
		}
		return withRoot + "@" + ref
	}
	return sourceWithServiceRoot(source, serviceRoot)
}

func discoverServiceRoots(packageDir, scanRoot string) ([]string, error) {
	if scanRoot == "" {
		scanRoot = "."
	}
	cleanRoot := "."
	if scanRoot != "." {
		var err error
		cleanRoot, err = cleanServiceRoot(scanRoot)
		if err != nil {
			return nil, err
		}
	}
	scanDir := packageDir
	if cleanRoot != "." {
		scanDir = filepath.Join(packageDir, filepath.FromSlash(cleanRoot))
	}
	info, err := os.Stat(scanDir)
	if err != nil {
		return nil, fmt.Errorf("scan root %q: %w", cleanRoot, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("scan root %q is not a directory", cleanRoot)
	}
	var roots []string
	if err := filepath.WalkDir(scanDir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !entry.IsDir() {
			return nil
		}
		if path != scanDir && skipDiscoveryDir(entry.Name()) {
			return filepath.SkipDir
		}
		if _, err := os.Stat(filepath.Join(path, "service.json")); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		rel, err := filepath.Rel(packageDir, path)
		if err != nil {
			return err
		}
		roots = append(roots, filepath.ToSlash(rel))
		return filepath.SkipDir
	}); err != nil {
		return nil, fmt.Errorf("discover service roots under %q: %w", cleanRoot, err)
	}
	sort.Strings(roots)
	if len(roots) == 0 {
		return nil, fmt.Errorf("no service roots found under %q", cleanRoot)
	}
	return roots, nil
}

func skipDiscoveryDir(name string) bool {
	return name == "node_modules" || name == ".git" || strings.HasPrefix(name, ".")
}

func (i *Importer) packNPM(ctx context.Context, spec, staging string) (preparedSource, error) {
	cmd := exec.CommandContext(ctx, "npm", "pack", spec, "--pack-destination", staging, "--json")
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return preparedSource{}, fmt.Errorf("npm pack %s: %w: %s", spec, err, strings.TrimSpace(stderr.String()))
	}
	packed, err := npmPackArtifactName(stdout.String())
	if err != nil {
		return preparedSource{}, err
	}
	artifactPath := filepath.Join(staging, filepath.Base(packed))
	packageDir := filepath.Join(staging, "package")
	if err := untarGz(artifactPath, packageDir); err != nil {
		return preparedSource{}, err
	}
	packageDir = normalizePackageDir(packageDir)
	b, err := os.ReadFile(artifactPath)
	if err != nil {
		return preparedSource{}, err
	}
	return preparedSource{ArtifactPath: artifactPath, PackageDir: packageDir, PackageSHA256: domain.HashBytes(b), PackageSource: "npm:" + spec, ServiceRoot: "."}, nil
}

func parseBuildPolicy(raw string) (BuildPolicy, error) {
	if raw == "" {
		return BuildAuto, nil
	}
	switch BuildPolicy(raw) {
	case BuildAuto, BuildAlways, BuildNever:
		return BuildPolicy(raw), nil
	default:
		return "", fmt.Errorf("invalid build policy %q: must be auto, always, or never", raw)
	}
}

func readManifest(packageDir string) (domain.ServiceManifest, error) {
	b, err := os.ReadFile(filepath.Join(packageDir, "service.json"))
	if err != nil {
		return domain.ServiceManifest{}, err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return domain.ServiceManifest{}, err
	}
	if _, ok := raw["id"]; ok {
		return domain.ServiceManifest{}, errors.New("service manifest must not define id; pass the service id as service import SERVICE SOURCE")
	}
	var manifest domain.ServiceManifest
	if err := json.Unmarshal(b, &manifest); err != nil {
		return domain.ServiceManifest{}, err
	}
	if err := domain.ValidateManifest(manifest); err != nil {
		return domain.ServiceManifest{}, err
	}
	return manifest, nil
}

func buildSourcePackage(ctx context.Context, prepared preparedSource, staging string, policy BuildPolicy, offline bool) (preparedSource, error) {
	if !prepared.BuildAllowed {
		if policy == BuildAlways && !prepared.BuildAllowed {
			return preparedSource{}, errors.New("--build=always is only supported for local directory and HTTPS Git sources")
		}
		return prepared, nil
	}
	entries, entryErr := parsePackageBinTargets(prepared.PackageDir)
	if entryErr != nil {
		return preparedSource{}, entryErr
	}
	entryExists := packageBinTargetsExist(prepared.PackageDir, entries)
	if policy == BuildNever {
		if !entryExists {
			return preparedSource{}, errors.New("package.json bin target does not exist")
		}
		if err := prepareSourceRuntimeDependencies(ctx, prepared.PackageDir, offline); err != nil {
			return preparedSource{}, err
		}
		prepared.RuntimeNodeModulesDir = existingNodeModulesDir(prepared.PackageDir)
		return packExistingPackage(ctx, prepared, staging)
	}
	scripts, err := readPackageScripts(prepared.PackageDir)
	if err != nil {
		return preparedSource{}, err
	}
	buildKind := selectBuildScript(scripts)
	if policy == BuildAuto && entryExists {
		if err := prepareSourceRuntimeDependencies(ctx, prepared.PackageDir, offline); err != nil {
			return preparedSource{}, err
		}
		prepared.RuntimeNodeModulesDir = existingNodeModulesDir(prepared.PackageDir)
		return packExistingPackage(ctx, prepared, staging)
	}
	if buildKind == "" {
		if policy == BuildAlways {
			return preparedSource{}, errors.New("--build=always requires package.json scripts.prepack, scripts.prepare, or scripts.build")
		}
		if len(entries) == 1 && !entryExists {
			return preparedSource{}, errors.New("package.json bin target does not exist and no build script is available")
		}
		return packExistingPackage(ctx, prepared, staging)
	}
	buildDir := filepath.Join(staging, "build")
	if err := os.RemoveAll(buildDir); err != nil {
		return preparedSource{}, err
	}
	if err := copyDir(prepared.PackageDir, buildDir); err != nil {
		return preparedSource{}, err
	}
	if err := npmInstall(ctx, buildDir, offline, false); err != nil {
		return preparedSource{}, err
	}
	if buildKind == "build" {
		if err := runNPM(ctx, buildDir, []string{"run", "build"}); err != nil {
			return preparedSource{}, err
		}
	}
	packed, err := npmPack(ctx, buildDir, filepath.Join(staging, "packed"))
	if err != nil {
		return preparedSource{}, err
	}
	packageDir := filepath.Join(staging, "built-package")
	if err := os.RemoveAll(packageDir); err != nil {
		return preparedSource{}, err
	}
	if err := untarGz(packed, packageDir); err != nil {
		return preparedSource{}, err
	}
	packageDir = normalizePackageDir(packageDir)
	b, err := os.ReadFile(packed)
	if err != nil {
		return preparedSource{}, err
	}
	prepared.ArtifactPath = packed
	prepared.PackageDir = packageDir
	prepared.PackageSHA256 = domain.HashBytes(b)
	prepared.RuntimeNodeModulesDir = existingNodeModulesDir(buildDir)
	return prepared, nil
}

func prepareSourceRuntimeDependencies(ctx context.Context, packageDir string, offline bool) error {
	if !hasLocalFileDependency(packageDir) {
		return nil
	}
	return npmInstall(ctx, packageDir, offline, true)
}

func hasLocalFileDependency(packageDir string) bool {
	deps, err := packageDependencies(packageDir)
	if err != nil {
		return false
	}
	for _, spec := range deps {
		if strings.HasPrefix(spec, "file:") {
			return true
		}
	}
	return false
}

func existingNodeModulesDir(packageDir string) string {
	dir := filepath.Join(packageDir, "node_modules")
	if info, err := os.Stat(dir); err == nil && info.IsDir() {
		return dir
	}
	return ""
}

func packExistingPackage(ctx context.Context, prepared preparedSource, staging string) (preparedSource, error) {
	packed, err := npmPack(ctx, prepared.PackageDir, filepath.Join(staging, "packed"))
	if err != nil {
		return preparedSource{}, err
	}
	packageDir := filepath.Join(staging, "packed-package")
	if err := os.RemoveAll(packageDir); err != nil {
		return preparedSource{}, err
	}
	if err := untarGz(packed, packageDir); err != nil {
		return preparedSource{}, err
	}
	packageDir = normalizePackageDir(packageDir)
	b, err := os.ReadFile(packed)
	if err != nil {
		return preparedSource{}, err
	}
	prepared.ArtifactPath = packed
	prepared.PackageDir = packageDir
	prepared.PackageSHA256 = domain.HashBytes(b)
	return prepared, nil
}

func readPackageScripts(packageDir string) (map[string]string, error) {
	b, err := os.ReadFile(filepath.Join(packageDir, "package.json"))
	if err != nil {
		return nil, errors.New("package.json cannot be read")
	}
	var pkg struct {
		Scripts map[string]string `json:"scripts"`
	}
	if err := json.Unmarshal(b, &pkg); err != nil {
		return nil, err
	}
	return pkg.Scripts, nil
}

func selectBuildScript(scripts map[string]string) string {
	for _, name := range []string{"prepack", "prepare", "build"} {
		if scripts[name] != "" {
			return name
		}
	}
	return ""
}

func inferPackageBin(packageDir string) (string, error) {
	return inferPackageBinForService(packageDir, "")
}

func inferPackageBinForService(packageDir, serviceName string) (string, error) {
	if serviceName != "" {
		entry, err := parsePackageBinForService(packageDir, serviceName)
		if err != nil {
			return "", err
		}
		if err := validatePackageFile(packageDir, entry, "package.json bin"); err != nil {
			return "", err
		}
		return entry, nil
	}
	entry, err := parsePackageBin(packageDir)
	if err != nil {
		return "", err
	}
	if err := validatePackageFile(packageDir, entry, "package.json bin"); err != nil {
		return "", err
	}
	return entry, nil
}

func parsePackageBin(packageDir string) (string, error) {
	return parsePackageBinForService(packageDir, "")
}

func parsePackageBinTargets(packageDir string) ([]string, error) {
	b, err := os.ReadFile(filepath.Join(packageDir, "package.json"))
	if err != nil {
		return nil, errors.New("package.json cannot be read")
	}
	var pkg struct {
		Bin any `json:"bin"`
	}
	if err := json.Unmarshal(b, &pkg); err != nil {
		return nil, err
	}
	switch bin := pkg.Bin.(type) {
	case string:
		if err := domain.ValidatePackageRelativePath("package.json bin", bin); err != nil {
			return nil, err
		}
		return []string{filepath.Clean(bin)}, nil
	case map[string]any:
		if len(bin) == 0 {
			return nil, errors.New("package.json bin is required")
		}
		entries := make([]string, 0, len(bin))
		for name, value := range bin {
			target, ok := value.(string)
			if !ok {
				return nil, fmt.Errorf("package.json bin %q target must be a string", name)
			}
			if err := domain.ValidatePackageRelativePath("package.json bin", target); err != nil {
				return nil, err
			}
			entries = append(entries, filepath.Clean(target))
		}
		return entries, nil
	}
	return nil, errors.New("package.json bin is required")
}

func packageBinTargetsExist(packageDir string, entries []string) bool {
	for _, entry := range entries {
		if err := validatePackageFile(packageDir, entry, "package.json bin"); err != nil {
			return false
		}
	}
	return true
}

func parsePackageBinForService(packageDir, serviceName string) (string, error) {
	b, err := os.ReadFile(filepath.Join(packageDir, "package.json"))
	if err != nil {
		return "", errors.New("package.json cannot be read")
	}
	var pkg struct {
		Bin any `json:"bin"`
	}
	if err := json.Unmarshal(b, &pkg); err != nil {
		return "", err
	}
	switch bin := pkg.Bin.(type) {
	case string:
		if err := domain.ValidatePackageRelativePath("package.json bin", bin); err != nil {
			return "", err
		}
		return filepath.Clean(bin), nil
	case map[string]any:
		if serviceName != "" {
			value, ok := bin[serviceName]
			if !ok {
				return "", fmt.Errorf("package.json bin missing entry for service %q", serviceName)
			}
			target, ok := value.(string)
			if !ok {
				return "", fmt.Errorf("package.json bin %q target must be a string", serviceName)
			}
			if err := domain.ValidatePackageRelativePath("package.json bin", target); err != nil {
				return "", err
			}
			return filepath.Clean(target), nil
		}
		if len(bin) != 1 {
			return "", fmt.Errorf("package.json bin must contain exactly one entry, got %d", len(bin))
		}
		for name, value := range bin {
			target, ok := value.(string)
			if !ok {
				return "", fmt.Errorf("package.json bin %q target must be a string", name)
			}
			if err := domain.ValidatePackageRelativePath("package.json bin", target); err != nil {
				return "", err
			}
			return filepath.Clean(target), nil
		}
	}
	return "", errors.New("package.json bin is required")
}

func validatePackageFile(packageDir, rel, kind string) error {
	if err := domain.ValidatePackageRelativePath(kind, rel); err != nil {
		return err
	}
	full := filepath.Join(packageDir, rel)
	cleanPackageDir, err := filepath.Abs(packageDir)
	if err != nil {
		return err
	}
	cleanFull, err := filepath.Abs(full)
	if err != nil {
		return err
	}
	relative, err := filepath.Rel(cleanPackageDir, cleanFull)
	if err != nil {
		return err
	}
	if relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) || filepath.IsAbs(relative) {
		return fmt.Errorf("%s %q must stay inside package", kind, rel)
	}
	info, err := os.Stat(cleanFull)
	if err != nil {
		return fmt.Errorf("%s %q does not exist: %w", kind, rel, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s %q must be a regular file", kind, rel)
	}
	return nil
}

func prepareRuntime(ctx context.Context, runtimeDir string, offline, reinstall bool) error {
	if reinstall {
		if err := os.RemoveAll(filepath.Join(runtimeDir, "node_modules")); err != nil {
			return err
		}
	}
	if !willRuntimeInstall(runtimeDir, reinstall) {
		return nil
	}
	return npmInstall(ctx, runtimeDir, offline, true)
}

// willRuntimeInstall reports whether prepareRuntime would run npmInstall for
// the tree at runtimeDir, without running anything. prepareRuntime itself
// branches on exactly this predicate, and the shared-tree gate (needsRuntimeInstall)
// asks the same question about the tree an import is about to build, so the
// two cannot drift apart: they call one function.
func willRuntimeInstall(runtimeDir string, reinstall bool) bool {
	if _, err := os.Stat(filepath.Join(runtimeDir, "package.json")); err != nil {
		return false
	}
	if !reinstall && runtimeDependenciesInstalled(runtimeDir) {
		return false
	}
	return packageLocalFileDependenciesAvailable(runtimeDir)
}

func runtimeDependenciesInstalled(runtimeDir string) bool {
	deps, err := packageDependencies(runtimeDir)
	if err != nil {
		return false
	}
	for name := range deps {
		if _, err := os.Stat(filepath.Join(runtimeDir, "node_modules", filepath.FromSlash(name))); err != nil {
			return false
		}
	}
	if len(deps) == 0 {
		if _, err := os.Stat(filepath.Join(runtimeDir, "node_modules")); err == nil {
			return true
		}
	}
	return len(deps) > 0
}

func packageLocalFileDependenciesAvailable(runtimeDir string) bool {
	deps, err := packageDependencies(runtimeDir)
	if err != nil {
		return false
	}
	optional := optionalDependencyNames(runtimeDir)
	for name, spec := range deps {
		if !strings.HasPrefix(spec, "file:") {
			continue
		}
		rel := strings.TrimPrefix(spec, "file:")
		if err := domain.ValidatePackageRelativePath("file dependency", rel); err != nil {
			return false
		}
		if _, err := os.Stat(filepath.Join(runtimeDir, rel)); err != nil {
			// npm skips an unresolvable optionalDependencies entry instead of
			// failing (verified: a missing optional file: target installs
			// cleanly), so a missing optional target must not veto the
			// install the way a missing regular one does.
			if optional[name] {
				continue
			}
			return false
		}
	}
	return true
}

// optionalDependencyNames reports the names declared under
// optionalDependencies. It is a separate read from packageDependencies
// because that function deliberately folds optionals into the must-be-carried
// set, and callers that need the optional distinction cannot recover it from
// the folded map.
func optionalDependencyNames(packageDir string) map[string]bool {
	b, err := os.ReadFile(filepath.Join(packageDir, "package.json"))
	if err != nil {
		return nil
	}
	var pkg struct {
		OptionalDependencies map[string]string `json:"optionalDependencies"`
	}
	if err := json.Unmarshal(b, &pkg); err != nil {
		return nil
	}
	names := make(map[string]bool, len(pkg.OptionalDependencies))
	for name := range pkg.OptionalDependencies {
		names[name] = true
	}
	return names
}

func packageDependencies(packageDir string) (map[string]string, error) {
	b, err := os.ReadFile(filepath.Join(packageDir, "package.json"))
	if err != nil {
		return nil, err
	}
	var pkg struct {
		Dependencies         map[string]string `json:"dependencies"`
		OptionalDependencies map[string]string `json:"optionalDependencies"`
		PeerDependencies     map[string]string `json:"peerDependencies"`
		PeerDependenciesMeta map[string]struct {
			Optional bool `json:"optional"`
		} `json:"peerDependenciesMeta"`
		OptionalDependenciesMeta map[string]struct {
			Optional bool `json:"optional"`
		} `json:"optionalDependenciesMeta"`
	}
	if err := json.Unmarshal(b, &pkg); err != nil {
		return nil, err
	}
	// npm install --omit=dev resolves dependencies, optionalDependencies, and
	// peerDependencies alike, so every field the install can pull from the
	// registry must be visible here. Missing one would let a package whose
	// only declarations are optionals look install-free: the shared-tree gate
	// would publish a registry-resolved tree as a pure function of the
	// package, and later imports would silently reuse whatever the first
	// import's registry served. OptionalDependencies override dependencies on
	// the same name, mirroring npm.
	//
	// The returned set answers "what would npm try to resolve", not "what is
	// optional": optionalDependencies entries stay in despite their name,
	// because an optional that npm CAN resolve lands in the tree with content
	// from the registry. The one exclusion is a peer marked optional through
	// peerDependenciesMeta: npm skips it silently when unresolvable (verified
	// on npm 11 -- even a resolvable optional peer is not auto-installed), so
	// its absence never makes the tree depend on the registry. Whatever the
	// import ends up carrying is captured by the content fingerprint instead,
	// so the entry stays out of the must-be-carried set rather than
	// predicting an install that never happens.
	optionalPeers := make(map[string]bool, len(pkg.PeerDependenciesMeta))
	for name, meta := range pkg.PeerDependenciesMeta {
		if meta.Optional {
			optionalPeers[name] = true
		}
	}
	deps := make(map[string]string, len(pkg.Dependencies)+len(pkg.OptionalDependencies)+len(pkg.PeerDependencies))
	for name, spec := range pkg.Dependencies {
		deps[name] = spec
	}
	for name, spec := range pkg.PeerDependencies {
		if optionalPeers[name] {
			continue
		}
		deps[name] = spec
	}
	for name, spec := range pkg.OptionalDependencies {
		deps[name] = spec
	}
	return deps, nil
}

func npmInstall(ctx context.Context, dir string, offline, omitDev bool) error {
	args := []string{"install", "--omit=dev"}
	if !omitDev {
		args = []string{"install"}
	}
	if _, err := os.Stat(filepath.Join(dir, "package-lock.json")); err == nil {
		args[0] = "ci"
	} else if _, err := os.Stat(filepath.Join(dir, "npm-shrinkwrap.json")); err == nil {
		args[0] = "ci"
	}
	if offline {
		args = append(args, "--offline")
	}
	return runNPM(ctx, dir, args)
}

func npmPack(ctx context.Context, dir, destination string) (string, error) {
	if err := os.MkdirAll(destination, 0o755); err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, "npm", "pack", "--pack-destination", destination, "--json")
	cmd.Dir = dir
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("npm pack: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	packed, err := npmPackArtifactName(stdout.String())
	if err != nil {
		return "", err
	}
	return filepath.Join(destination, filepath.Base(packed)), nil
}

func npmPackArtifactName(output string) (string, error) {
	if strings.TrimSpace(output) == "" {
		return "", errors.New("npm pack did not produce a .tgz artifact")
	}
	var packed []struct {
		Filename string `json:"filename"`
	}
	if err := json.Unmarshal([]byte(output), &packed); err != nil {
		return "", fmt.Errorf("parse npm pack JSON output: %w", err)
	}
	if len(packed) != 1 || !strings.HasSuffix(strings.ToLower(packed[0].Filename), ".tgz") {
		return "", errors.New("npm pack did not produce a .tgz artifact")
	}
	return filepath.Base(packed[0].Filename), nil
}

func runNPM(ctx context.Context, dir string, args []string) error {
	_, err := runNPMOutput(ctx, dir, args)
	return err
}

func runNPMOutput(ctx context.Context, dir string, args []string) (string, error) {
	cmd := exec.CommandContext(ctx, "npm", args...)
	cmd.Dir = dir
	var out strings.Builder
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("npm %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(out.String()))
	}
	return out.String(), nil
}

func replaceServiceDir(serviceDir, preparedDir string) (func() error, func() error, error) {
	parent := filepath.Dir(serviceDir)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return nil, nil, err
	}
	backupDir := filepath.Join(parent, "."+filepath.Base(serviceDir)+previousDirSuffix)
	if err := os.RemoveAll(backupDir); err != nil {
		return nil, nil, err
	}
	hadPrevious := false
	if _, err := os.Stat(serviceDir); err == nil {
		hadPrevious = true
		if err := os.Rename(serviceDir, backupDir); err != nil {
			return nil, nil, err
		}
	} else if err != nil && !os.IsNotExist(err) {
		return nil, nil, err
	}
	if err := os.Rename(preparedDir, serviceDir); err != nil {
		if hadPrevious {
			_ = os.Rename(backupDir, serviceDir)
		}
		return nil, nil, err
	}
	rollback := func() error {
		if err := os.RemoveAll(serviceDir); err != nil {
			return err
		}
		if hadPrevious {
			return os.Rename(backupDir, serviceDir)
		}
		return nil
	}
	cleanup := func() error {
		return os.RemoveAll(backupDir)
	}
	return rollback, cleanup, nil
}

func copyFile(src, dst string, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func copyDir(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil || rel == "." {
			return err
		}
		target := filepath.Join(dst, rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.MkdirAll(target, info.Mode().Perm())
		}
		if info.Mode().Type() != 0 {
			return nil
		}
		return copyFile(path, target, info.Mode().Perm())
	})
}

func tarGzDir(src, dst string) error {
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()
	gz := gzip.NewWriter(out)
	defer gz.Close()
	tw := tar.NewWriter(gz)
	defer tw.Close()
	return filepath.WalkDir(src, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == src {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !d.IsDir() && info.Mode().Type() != 0 {
			return nil
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		hdr, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		hdr.Name = filepath.ToSlash(filepath.Join("package", rel))
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		defer in.Close()
		_, err = io.Copy(tw, in)
		return err
	})
}

func untarGz(src, dst string) error {
	file, err := os.Open(src)
	if err != nil {
		return err
	}
	defer file.Close()
	gz, err := gzip.NewReader(file)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		clean := filepath.Clean(hdr.Name)
		if strings.HasPrefix(clean, "..") || filepath.IsAbs(clean) {
			return fmt.Errorf("unsafe archive path %q", hdr.Name)
		}
		target := filepath.Join(dst, clean)
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, os.FileMode(hdr.Mode).Perm()); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, os.FileMode(hdr.Mode).Perm())
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(out, tr)
			closeErr := out.Close()
			if copyErr != nil {
				return copyErr
			}
			if closeErr != nil {
				return closeErr
			}
		}
	}
}

// Unix permission bits recorded in the external attributes are honored whatever
// the creator host, as long as the owner can read the entry; directories also get owner rwx.
func zipEntryPerm(h *zip.FileHeader) fs.FileMode {
	unix := fs.FileMode(h.ExternalAttrs>>16) & 0o777
	if unix&0o400 == 0 {
		// Nothing the owner can read counts as nothing recorded.
		unix = 0
	}
	if h.FileInfo().IsDir() {
		if unix == 0 {
			return 0o755
		}
		return unix | 0o700
	}
	switch {
	case unix != 0:
		return unix
	case h.ExternalAttrs&1 != 0:
		return 0o444
	default:
		return 0o644
	}
}

func unzip(src, dst string) error {
	r, err := zip.OpenReader(src)
	if err != nil {
		return err
	}
	defer r.Close()
	for _, file := range r.File {
		clean := filepath.Clean(file.Name)
		if strings.HasPrefix(clean, "..") || filepath.IsAbs(clean) {
			return fmt.Errorf("unsafe archive path %q", file.Name)
		}
		target := filepath.Join(dst, clean)
		if file.FileInfo().IsDir() {
			if err := os.MkdirAll(target, zipEntryPerm(&file.FileHeader)); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		in, err := file.Open()
		if err != nil {
			return err
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, zipEntryPerm(&file.FileHeader))
		if err != nil {
			_ = in.Close()
			return err
		}
		_, copyErr := io.Copy(out, in)
		closeIn := in.Close()
		closeOut := out.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeIn != nil {
			return closeIn
		}
		if closeOut != nil {
			return closeOut
		}
	}
	return nil
}

func normalizePackageDir(root string) string {
	if _, err := os.Stat(filepath.Join(root, "service.json")); err == nil {
		return root
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 1 || !entries[0].IsDir() {
		return root
	}
	return filepath.Join(root, entries[0].Name())
}
