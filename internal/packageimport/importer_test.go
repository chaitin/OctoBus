package packageimport

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"octobus/internal/domain"
	"octobus/internal/store"
)

func TestImporterImportsDirectoryPackage(t *testing.T) {
	dataDir, s := openTestStore(t)
	pkg := writeTestPackage(t, t.TempDir(), `{"schema":"chaitin.octobus.service.v1","name":"echo-wrapper","proto":{"roots":["proto"],"files":["proto/echo.proto"]}}`)
	res, err := (&Importer{DataDir: dataDir, Store: s}).Import(context.Background(), Options{ServiceID: "echo", Source: pkg, Offline: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Service.ID != "echo" || res.Service.Name != "echo-wrapper" || res.Service.PackageSHA256 == "" || len(res.Service.Methods) != 1 {
		t.Fatalf("unexpected import result: %+v", res.Service)
	}
	if res.Service.RuntimeMode != domain.RuntimeModeLongRunning {
		t.Fatalf("runtime mode=%q", res.Service.RuntimeMode)
	}
	if res.Manifest.Name != "echo-wrapper" || res.Service.ServiceRoot != "." {
		t.Fatalf("single service metadata regressed: result=%+v manifest=%+v", res.Service, res.Manifest)
	}
	if res.Service.NodeEntry != filepath.Clean("bin/echo.js") {
		t.Fatalf("node entry=%q", res.Service.NodeEntry)
	}
	for _, path := range []string{res.Service.PackageArtifactPath, res.Service.DescriptorPath, filepath.Join(dataDir, "artifacts/services/echo/runtime/service.json")} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("expected artifact %s: %v", path, err)
		}
	}
}

func TestImporterDryRunPreviewsServiceWithoutCommitting(t *testing.T) {
	dataDir, s := openTestStore(t)
	pkg := writeTestPackage(t, t.TempDir(), `{"schema":"chaitin.octobus.service.v1","name":"echo-wrapper","proto":{"roots":["proto"],"files":["proto/echo.proto"]}}`)
	var events []ImportProgressEvent
	res, err := (&Importer{DataDir: dataDir, Store: s}).Import(context.Background(), Options{
		ServiceID: "echo",
		Source:    pkg,
		Offline:   true,
		DryRun:    true,
		Progress: func(event ImportProgressEvent) error {
			events = append(events, event)
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.DryRun || res.Update {
		t.Fatalf("dry run flags regressed: dry_run=%v update=%v", res.DryRun, res.Update)
	}
	svc := res.Service
	if svc.ID != "echo" || svc.Name != "echo-wrapper" || svc.RuntimeMode != domain.RuntimeModeLongRunning {
		t.Fatalf("preview metadata regressed: %+v", svc)
	}
	if svc.NodeEntry != filepath.Clean("bin/echo.js") || svc.ServiceRoot != "." || svc.DescriptorVersion == "" || svc.DescriptorSHA256 == "" {
		t.Fatalf("preview entry or descriptor regressed: %+v", svc)
	}
	if len(svc.Methods) != 1 || svc.Methods[0].FullName != "echo.v1.EchoService/Echo" {
		t.Fatalf("preview methods regressed: %+v", svc.Methods)
	}
	if res.Manifest.Name != "echo-wrapper" {
		t.Fatalf("preview manifest regressed: %+v", res.Manifest)
	}
	if _, err := s.GetService(context.Background(), "echo"); err == nil {
		t.Fatal("dry run committed the service")
	}
	if _, err := os.Stat(filepath.Join(dataDir, "artifacts", "services", "echo")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dry run created the service dir: err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "artifacts", "services", ".staging-echo")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dry run left staging behind: err=%v", err)
	}
	for _, stage := range []string{"prepare_source", "build_package", "validate_manifest", "compile_descriptor", "preview"} {
		if !hasImportProgressStage(events, stage) {
			t.Fatalf("missing progress stage %q in %+v", stage, events)
		}
	}
	for _, stage := range []string{"prepare_runtime", "commit_service"} {
		if hasImportProgressStage(events, stage) {
			t.Fatalf("dry run reported skipped stage %q in %+v", stage, events)
		}
	}
}

func TestImporterDryRunOnExistingServiceReportsUpdate(t *testing.T) {
	ctx := context.Background()
	dataDir, s := openTestStore(t)
	importer := &Importer{DataDir: dataDir, Store: s}
	manifest := `{"schema":"chaitin.octobus.service.v1","name":"echo-wrapper","proto":{"roots":["proto"],"files":["proto/echo.proto"]}}`
	stored, err := importer.Import(ctx, Options{ServiceID: "echo", Source: writeTestPackage(t, t.TempDir(), manifest), Offline: true})
	if err != nil {
		t.Fatal(err)
	}

	updatedPkg := writeTestPackage(t, t.TempDir(), manifest)
	writeTestFile(t, filepath.Join(updatedPkg, "proto/echo.proto"), `syntax = "proto3";
package echo.v1;
service EchoService {
  rpc Echo(EchoRequest) returns (EchoResponse);
  rpc Ping(EchoRequest) returns (EchoResponse);
}
message EchoRequest { string text = 1; }
message EchoResponse { string text = 1; }
`, 0o644)
	res, err := importer.Import(ctx, Options{ServiceID: "echo", Source: updatedPkg, Offline: true, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if !res.DryRun || !res.Update {
		t.Fatalf("existing service not reported as update: dry_run=%v update=%v", res.DryRun, res.Update)
	}
	if len(res.Service.Methods) != 2 {
		t.Fatalf("preview methods regressed: %+v", res.Service.Methods)
	}
	current, err := s.GetService(ctx, "echo")
	if err != nil {
		t.Fatal(err)
	}
	if current.DescriptorSHA256 != stored.Service.DescriptorSHA256 || current.PackageSHA256 != stored.Service.PackageSHA256 {
		t.Fatalf("dry run replaced the stored service: current=%+v stored=%+v", current, stored.Service)
	}
}

func TestImporterDryRunRecursivePreviewsAllServices(t *testing.T) {
	dataDir, s := openTestStore(t)
	fixture := writeMultiServiceTestPackage(t, t.TempDir())
	var events []ImportProgressEvent
	res, err := (&Importer{DataDir: dataDir, Store: s}).ImportRecursive(context.Background(), Options{
		Source:  fixture.Root,
		Offline: true,
		Build:   "never",
		DryRun:  true,
		Progress: func(event ImportProgressEvent) error {
			events = append(events, event)
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.DryRun || res.ServiceCount != len(fixture.Services) || len(res.Services) != len(fixture.Services) {
		t.Fatalf("recursive dry run result regressed: %+v", res)
	}
	if len(res.Existing) != 0 {
		t.Fatalf("recursive dry run reported existing services: %+v", res.Existing)
	}
	previewed := make(map[string]domain.Service, len(res.Services))
	for _, svc := range res.Services {
		previewed[svc.ID] = svc
	}
	for _, want := range fixture.Services {
		svc, ok := previewed[want.ID]
		if !ok {
			t.Fatalf("recursive dry run missed service %s: %+v", want.ID, res.Services)
		}
		if svc.ServiceRoot != want.ServiceRoot || svc.NodeEntry != want.NodeEntry {
			t.Fatalf("preview metadata regressed for %s: %+v", want.ID, svc)
		}
		if len(svc.Methods) != 1 || svc.Methods[0].FullName != want.MethodFull {
			t.Fatalf("preview methods regressed for %s: %+v", want.ID, svc.Methods)
		}
		if _, err := os.Stat(filepath.Join(dataDir, "artifacts", "services", want.ID)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("recursive dry run created service dir %s: err=%v", want.ID, err)
		}
	}
	services, err := s.ListServices(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(services) != 0 {
		t.Fatalf("recursive dry run committed services: %+v", services)
	}
	if !hasImportProgressStage(events, "preview") {
		t.Fatalf("missing preview progress stage in %+v", events)
	}
	for _, stage := range []string{"prepare_runtime", "commit_service"} {
		if hasImportProgressStage(events, stage) {
			t.Fatalf("recursive dry run reported skipped stage %q in %+v", stage, events)
		}
	}
}

func TestImporterDryRunRecursiveReportsExistingServices(t *testing.T) {
	ctx := context.Background()
	dataDir, s := openTestStore(t)
	fixture := writeMultiServiceTestPackage(t, t.TempDir())
	importer := &Importer{DataDir: dataDir, Store: s}
	if _, err := importer.ImportRecursive(ctx, Options{Source: fixture.Root, Offline: true, Build: "never"}); err != nil {
		t.Fatal(err)
	}
	res, err := importer.ImportRecursive(ctx, Options{Source: fixture.Root, Offline: true, Build: "never", DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if !res.DryRun || len(res.Existing) != len(fixture.Services) {
		t.Fatalf("recursive dry run existing services=%+v want %d", res.Existing, len(fixture.Services))
	}
	for _, want := range fixture.Services {
		if !slices.Contains(res.Existing, want.ID) {
			t.Fatalf("recursive dry run missed existing service %s: %+v", want.ID, res.Existing)
		}
	}
}

func TestImporterConcurrentImportsOfSameServiceDoNotClobberStaging(t *testing.T) {
	dataDir, s := openTestStore(t)
	pkg := writeTestPackage(t, t.TempDir(), `{"schema":"chaitin.octobus.service.v1","name":"echo-wrapper","proto":{"roots":["proto"],"files":["proto/echo.proto"]}}`)

	barrierReached := make(chan struct{})
	releaseFirst := make(chan struct{})
	waitingReported := make(chan struct{})

	// The first import parks inside the pipeline with its staging tree fully
	// populated, so a second import has something to clobber.
	firstDone := make(chan error, 1)
	go func() {
		_, err := (&Importer{DataDir: dataDir, Store: s}).Import(context.Background(), Options{
			ServiceID: "echo",
			Source:    pkg,
			Offline:   true,
			Build:     "never",
			Progress: func(event ImportProgressEvent) error {
				if event.Stage == "compile_descriptor" {
					close(barrierReached)
					<-releaseFirst
				}
				return nil
			},
		})
		firstDone <- err
	}()
	<-barrierReached

	secondDone := make(chan error, 1)
	go func() {
		_, err := (&Importer{DataDir: dataDir, Store: s}).Import(context.Background(), Options{
			ServiceID: "echo",
			Source:    pkg,
			Offline:   true,
			Build:     "never",
			Progress: func(event ImportProgressEvent) error {
				if event.Stage == "waiting_for_import_lock" {
					close(waitingReported)
				}
				return nil
			},
		})
		secondDone <- err
	}()

	// A second import of the same service must wait for the running one. When
	// it did not, it ran to completion here and wiped the first import's
	// staging tree out from under it.
	var secondErr error
	secondFinishedWhileFirstRan := false
	select {
	case <-waitingReported:
	case secondErr = <-secondDone:
		secondFinishedWhileFirstRan = true
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for the second import to report its state")
	}
	if secondFinishedWhileFirstRan {
		t.Fatalf("second import finished (err=%v) while the first import was still running", secondErr)
	}
	close(releaseFirst)

	if err := <-firstDone; err != nil {
		t.Fatalf("first import failed because a second import ran concurrently: %v", err)
	}
	if secondErr = <-secondDone; secondErr != nil {
		t.Fatalf("second import failed: %v", secondErr)
	}
	stored, err := s.GetService(context.Background(), "echo")
	if err != nil {
		t.Fatal(err)
	}
	if stored.PackageSHA256 == "" || len(stored.Methods) != 1 {
		t.Fatalf("stored service regressed: %+v", stored)
	}
}

// A queued import whose caller goes away must give up, not wait for the running
// import and then work for nobody.
func TestImporterImportLockHonorsContextWhileWaiting(t *testing.T) {
	dataDir, s := openTestStore(t)
	pkg := writeTestPackage(t, t.TempDir(), `{"schema":"chaitin.octobus.service.v1","name":"echo-wrapper","proto":{"roots":["proto"],"files":["proto/echo.proto"]}}`)

	barrierReached := make(chan struct{})
	releaseFirst := make(chan struct{})
	firstDone := make(chan error, 1)
	go func() {
		_, err := (&Importer{DataDir: dataDir, Store: s}).Import(context.Background(), Options{
			ServiceID: "echo",
			Source:    pkg,
			Offline:   true,
			Build:     "never",
			Progress: func(event ImportProgressEvent) error {
				if event.Stage == "compile_descriptor" {
					close(barrierReached)
					<-releaseFirst
				}
				return nil
			},
		})
		firstDone <- err
	}()
	<-barrierReached

	waiting := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	secondDone := make(chan error, 1)
	go func() {
		_, err := (&Importer{DataDir: dataDir, Store: s}).Import(ctx, Options{
			ServiceID: "echo",
			Source:    pkg,
			Offline:   true,
			Build:     "never",
			Progress: func(event ImportProgressEvent) error {
				if event.Stage == "waiting_for_import_lock" {
					close(waiting)
				}
				return nil
			},
		})
		secondDone <- err
	}()
	select {
	case <-waiting:
	case <-time.After(30 * time.Second):
		t.Fatal("second import never reported that it was waiting")
	}
	cancel()
	select {
	case err := <-secondDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled import err=%v want context.Canceled", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("cancelled import kept waiting for the import lock")
	}

	close(releaseFirst)
	if err := <-firstDone; err != nil {
		t.Fatalf("running import failed: %v", err)
	}
}

func TestOptionsUploadIsInternalOnly(t *testing.T) {
	opts := Options{
		ServiceID: "echo",
		Name:      "Echo",
		Source:    "client-upload:fixture",
		Offline:   true,
		Reinstall: true,
		Build:     "never",
		Recursive: true,
		Upload: &UploadedSource{
			Kind:          UploadKindDirectory,
			Path:          "/tmp/octobus-upload/package.tgz",
			DisplaySource: "client-upload:fixture",
		},
		Progress: func(ImportProgressEvent) error { return nil },
	}
	raw, err := json.Marshal(opts)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, hidden := range []string{`"upload"`, `"Upload"`, "octobus-upload", "package.tgz", "progress"} {
		if strings.Contains(text, hidden) {
			t.Fatalf("Options JSON leaked internal field %q in %s", hidden, text)
		}
	}

	var decoded Options
	if err := json.Unmarshal([]byte(`{"service_id":"echo","source":"fixture","upload":{"kind":"directory","path":"/tmp/leak","display_source":"leak"}}`), &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.ServiceID != "echo" || decoded.Source != "fixture" {
		t.Fatalf("decoded public fields regressed: %+v", decoded)
	}
	if decoded.Upload != nil {
		t.Fatalf("decoded internal upload from JSON: %+v", decoded.Upload)
	}
}

func TestImporterReportsSingleServiceProgress(t *testing.T) {
	dataDir, s := openTestStore(t)
	pkg := writeTestPackage(t, t.TempDir(), `{"schema":"chaitin.octobus.service.v1","name":"echo-wrapper","proto":{"roots":["proto"],"files":["proto/echo.proto"]}}`)
	var events []ImportProgressEvent
	_, err := (&Importer{DataDir: dataDir, Store: s}).Import(context.Background(), Options{
		ServiceID: "echo",
		Source:    pkg,
		Offline:   true,
		Progress: func(event ImportProgressEvent) error {
			events = append(events, event)
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, stage := range []string{"prepare_source", "build_package", "validate_manifest", "prepare_runtime", "compile_descriptor", "commit_service"} {
		if !hasImportProgressStage(events, stage) {
			t.Fatalf("missing progress stage %q in %+v", stage, events)
		}
	}
}

func TestImporterProgressErrorAbortsAndCleansStaging(t *testing.T) {
	dataDir, s := openTestStore(t)
	pkg := writeTestPackage(t, t.TempDir(), `{"schema":"chaitin.octobus.service.v1","name":"echo-wrapper","proto":{"roots":["proto"],"files":["proto/echo.proto"]}}`)
	progressErr := errors.New("progress sink closed")
	_, err := (&Importer{DataDir: dataDir, Store: s}).Import(context.Background(), Options{
		ServiceID: "echo",
		Source:    pkg,
		Offline:   true,
		Progress: func(event ImportProgressEvent) error {
			if event.Stage == "build_package" {
				return progressErr
			}
			return nil
		},
	})
	if !errors.Is(err, progressErr) {
		t.Fatalf("err=%v want %v", err, progressErr)
	}
	if _, err := s.GetService(context.Background(), "echo"); err == nil {
		t.Fatal("service was committed after progress failure")
	}
	if _, err := os.Stat(filepath.Join(dataDir, "artifacts", "services", ".staging-echo")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staging cleanup err=%v", err)
	}
}

func TestImporterImportsDirectoryPackageServiceRoot(t *testing.T) {
	dataDir, s := openTestStore(t)
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "package.json"), `{"name":"multi","version":"1.0.0","bin":{"hanqing-ticket":"bin/hanqing-ticket.js","other-service":"bin/other.js"},"files":["bin","Hanqing_Ticket","Other"]}`, 0o644)
	if err := os.MkdirAll(filepath.Join(root, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(root, "bin/hanqing-ticket.js"), "#!/bin/sh\n", 0o755)
	writeTestFile(t, filepath.Join(root, "bin/other.js"), "#!/bin/sh\n", 0o755)
	serviceRoot := filepath.Join(root, "Hanqing_Ticket")
	if err := os.MkdirAll(filepath.Join(serviceRoot, "proto"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(serviceRoot, "service.json"), `{"schema":"chaitin.octobus.service.v1","name":"hanqing-ticket","configSchema":"config.schema.json","secretSchema":"secret.schema.json","proto":{"roots":["proto"],"files":["proto/hanqing_ticket.proto"]}}`, 0o644)
	writeTestFile(t, filepath.Join(serviceRoot, "config.schema.json"), `{"type":"object"}`, 0o644)
	writeTestFile(t, filepath.Join(serviceRoot, "secret.schema.json"), `{"type":"object"}`, 0o644)
	writeTestFile(t, filepath.Join(serviceRoot, "proto/hanqing_ticket.proto"), `syntax = "proto3";
package hanqing.ticket.v1;
service TicketService { rpc List(ListRequest) returns (ListResponse); }
message ListRequest { string query = 1; }
message ListResponse { string text = 1; }
`, 0o644)

	source := root + "//Hanqing_Ticket"
	res, err := (&Importer{DataDir: dataDir, Store: s}).Import(context.Background(), Options{ServiceID: "hanqing", Source: source, Offline: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Service.ServiceRoot != "Hanqing_Ticket" || res.Service.PackageSource != source || res.Service.NodeEntry != filepath.Clean("bin/hanqing-ticket.js") {
		t.Fatalf("unexpected service import metadata: %+v", res.Service)
	}
	for _, path := range []string{
		filepath.Join(dataDir, "artifacts/services/hanqing/package/package.json"),
		filepath.Join(dataDir, "artifacts/services/hanqing/package/Hanqing_Ticket/service.json"),
		filepath.Join(dataDir, "artifacts/services/hanqing/runtime/package.json"),
		filepath.Join(dataDir, "artifacts/services/hanqing/runtime/Hanqing_Ticket/service.json"),
		res.Service.ConfigSchemaPath,
		res.Service.SecretSchemaPath,
	} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("expected service-root artifact %s: %v", path, err)
		}
	}
	if len(res.Service.Methods) != 1 || res.Service.Methods[0].FullName != "hanqing.ticket.v1.TicketService/List" {
		t.Fatalf("descriptor was not compiled from service root: %+v", res.Service.Methods)
	}
}

func TestImporterImportsUploadedDirectoryPackageServiceRoot(t *testing.T) {
	dataDir, s := openTestStore(t)
	pkg := writeMultiServiceTestPackage(t, t.TempDir())
	uploadPath := filepath.Join(t.TempDir(), "multi-upload.tgz")
	if err := tarGzDir(pkg.Root, uploadPath); err != nil {
		t.Fatal(err)
	}

	res, err := (&Importer{DataDir: dataDir, Store: s}).Import(context.Background(), Options{
		ServiceID: "alpha-service",
		Source:    "client-upload:multi-upload//vendor__alpha",
		Upload:    &UploadedSource{Kind: UploadKindDirectory, Path: uploadPath},
		Build:     "never",
		Offline:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Service.PackageSource != "client-upload:multi-upload//vendor__alpha" || res.Service.ServiceRoot != "vendor__alpha" || res.Service.NodeEntry != filepath.Clean("bin/alpha-service.js") {
		t.Fatalf("uploaded service-root metadata mismatch: %+v", res.Service)
	}
	if strings.Contains(res.Service.PackageSource, uploadPath) {
		t.Fatalf("uploaded service-root package source leaked a local path: %+v", res.Service)
	}
	stored, err := s.GetService(context.Background(), "alpha-service")
	if err != nil {
		t.Fatal(err)
	}
	if stored.PackageSource != res.Service.PackageSource || stored.ServiceRoot != res.Service.ServiceRoot {
		t.Fatalf("stored uploaded service-root metadata mismatch: %+v", stored)
	}
}

func TestImporterImportRecursiveImportsMultiServicePackage(t *testing.T) {
	dataDir, s := openTestStore(t)
	pkg := writeMultiServiceTestPackage(t, t.TempDir())
	var events []ImportProgressEvent
	res, err := (&Importer{DataDir: dataDir, Store: s}).ImportRecursive(context.Background(), Options{
		Source:    pkg.Root,
		Recursive: true,
		Offline:   true,
		Build:     "never",
		Progress: func(event ImportProgressEvent) error {
			events = append(events, event)
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !hasImportProgressStage(events, "prepare_source") || !hasImportProgressStage(events, "prepare_runtime") {
		t.Fatalf("recursive import missing package-level progress: %+v", events)
	}
	compileEvents := 0
	for _, event := range events {
		if event.Stage == "compile_descriptor" {
			compileEvents++
			if event.Current == 0 || event.Total != len(pkg.Services) || event.ServiceID == "" {
				t.Fatalf("bad recursive compile progress event: %+v", event)
			}
		}
	}
	if compileEvents != len(pkg.Services) {
		t.Fatalf("compile progress events=%d want %d in %+v", compileEvents, len(pkg.Services), events)
	}
	if res.ServiceCount != len(pkg.Services) || len(res.Services) != len(pkg.Services) || len(res.Manifests) != len(pkg.Services) {
		t.Fatalf("unexpected recursive result: %+v", res)
	}
	gotByID := map[string]domain.Service{}
	for _, svc := range res.Services {
		gotByID[svc.ID] = svc
	}
	for _, want := range pkg.Services {
		svc, ok := gotByID[want.ID]
		if !ok {
			t.Fatalf("service %s missing from result: %+v", want.ID, res.Services)
		}
		if svc.Name != want.ID+" display" || svc.PackageSource != sourceWithServiceRoot(pkg.Root, want.ServiceRoot) || svc.ServiceRoot != want.ServiceRoot || svc.NodeEntry != filepath.Clean(want.NodeEntry) {
			t.Fatalf("service %s metadata mismatch: %+v", want.ID, svc)
		}
		if len(svc.Methods) != 1 || svc.Methods[0].FullName != want.MethodFull {
			t.Fatalf("service %s methods mismatch: %+v", want.ID, svc.Methods)
		}
		for _, path := range []string{svc.PackageArtifactPath, svc.DescriptorPath, svc.ConfigSchemaPath, svc.SecretSchemaPath} {
			if _, err := os.Stat(path); err != nil {
				t.Fatalf("service %s expected artifact %s: %v", want.ID, path, err)
			}
		}
		stored, err := s.GetService(context.Background(), want.ID)
		if err != nil {
			t.Fatal(err)
		}
		if stored.PackageSource != svc.PackageSource || stored.ServiceRoot != svc.ServiceRoot {
			t.Fatalf("stored service %s mismatch: %+v", want.ID, stored)
		}
	}
}

func TestImporterImportRecursiveUploadedDirectoryPackageSources(t *testing.T) {
	dataDir, s := openTestStore(t)
	pkg := writeMultiServiceTestPackage(t, t.TempDir())
	uploadPath := filepath.Join(t.TempDir(), "multi-upload.tgz")
	if err := tarGzDir(pkg.Root, uploadPath); err != nil {
		t.Fatal(err)
	}

	res, err := (&Importer{DataDir: dataDir, Store: s}).ImportRecursive(context.Background(), Options{
		Source:    "client-upload:multi-upload//nested",
		Upload:    &UploadedSource{Kind: UploadKindDirectory, Path: uploadPath},
		Recursive: true,
		Build:     "never",
		Offline:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.ServiceCount != 1 || len(res.Services) != 1 {
		t.Fatalf("unexpected uploaded recursive result: %+v", res)
	}
	svc := res.Services[0]
	if svc.ID != "gamma-service" || svc.ServiceRoot != "nested/vendor__gamma" || svc.PackageSource != "client-upload:multi-upload//nested/vendor__gamma" {
		t.Fatalf("uploaded recursive service metadata mismatch: %+v", svc)
	}
	if strings.Contains(svc.PackageSource, uploadPath) {
		t.Fatalf("uploaded recursive package source leaked upload path: %+v", svc)
	}
	stored, err := s.GetService(context.Background(), "gamma-service")
	if err != nil {
		t.Fatal(err)
	}
	if stored.PackageSource != svc.PackageSource || stored.ServiceRoot != svc.ServiceRoot {
		t.Fatalf("stored uploaded recursive metadata mismatch: %+v", stored)
	}
}

func TestImporterImportRecursiveHonorsScanRoot(t *testing.T) {
	dataDir, s := openTestStore(t)
	pkg := writeMultiServiceTestPackage(t, t.TempDir())
	res, err := (&Importer{DataDir: dataDir, Store: s}).ImportRecursive(context.Background(), Options{Source: pkg.Root + "//nested", Recursive: true, Offline: true, Build: "never"})
	if err != nil {
		t.Fatal(err)
	}
	if res.ServiceCount != 1 || len(res.Services) != 1 || res.Services[0].ID != "gamma-service" || res.Services[0].ServiceRoot != "nested/vendor__gamma" {
		t.Fatalf("unexpected scan-root recursive result: %+v", res)
	}
	if _, err := s.GetService(context.Background(), "alpha-service"); err == nil {
		t.Fatal("service outside scan root was imported")
	}
}

func TestImporterImportRecursiveImportsRootService(t *testing.T) {
	dataDir, s := openTestStore(t)
	pkg := writeTestPackage(t, t.TempDir(), `{"schema":"chaitin.octobus.service.v1","name":"echo-wrapper","displayName":"Echo Wrapper","proto":{"roots":["proto"],"files":["proto/echo.proto"]}}`)
	res, err := (&Importer{DataDir: dataDir, Store: s}).ImportRecursive(context.Background(), Options{Source: pkg, Recursive: true, Offline: true, Build: "never"})
	if err != nil {
		t.Fatal(err)
	}
	if res.ServiceCount != 1 || len(res.Services) != 1 {
		t.Fatalf("unexpected root recursive result: %+v", res)
	}
	svc := res.Services[0]
	if svc.ID != "echo-wrapper" || svc.Name != "Echo Wrapper" || svc.ServiceRoot != "." || svc.PackageSource != pkg {
		t.Fatalf("root service metadata mismatch: %+v", svc)
	}
}

func TestImporterImportRecursivePrevalidationFailuresKeepStoreEmpty(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, pkg multiServiceTestPackage) string
		want  string
	}{
		{
			name: "duplicate id",
			setup: func(t *testing.T, pkg multiServiceTestPackage) string {
				updateMultiServiceManifestName(t, pkg.Root, "vendor__beta", "alpha-service")
				return pkg.Root
			},
			want: "duplicate service id",
		},
		{
			name: "invalid id",
			setup: func(t *testing.T, pkg multiServiceTestPackage) string {
				updateMultiServiceManifestName(t, pkg.Root, "vendor__alpha", "bad/id")
				updatePackageBin(t, pkg.Root, func(bin map[string]string) {
					bin["bad/id"] = "bin/alpha-service.js"
				})
				return pkg.Root
			},
			want: "invalid service id",
		},
		{
			name: "missing bin",
			setup: func(t *testing.T, pkg multiServiceTestPackage) string {
				updatePackageBin(t, pkg.Root, func(bin map[string]string) {
					delete(bin, "beta-service")
				})
				return pkg.Root
			},
			want: "package.json bin",
		},
		{
			name: "missing schema",
			setup: func(t *testing.T, pkg multiServiceTestPackage) string {
				if err := os.Remove(filepath.Join(pkg.Root, "vendor__alpha", "config.schema.json")); err != nil {
					t.Fatal(err)
				}
				return pkg.Root
			},
			want: "configSchema",
		},
		{
			name: "bad proto",
			setup: func(t *testing.T, pkg multiServiceTestPackage) string {
				writeTestFile(t, filepath.Join(pkg.Root, "vendor__alpha", "proto", "service.proto"), "not proto\n", 0o644)
				return pkg.Root
			},
			want: "compile service vendor__alpha descriptor",
		},
		{
			name: "empty scan root",
			setup: func(t *testing.T, pkg multiServiceTestPackage) string {
				if err := os.MkdirAll(filepath.Join(pkg.Root, "empty-scan"), 0o755); err != nil {
					t.Fatal(err)
				}
				writeTestFile(t, filepath.Join(pkg.Root, "empty-scan", "README.md"), "empty\n", 0o644)
				updatePackageFiles(t, pkg.Root, func(files []string) []string {
					return append(files, "empty-scan")
				})
				return pkg.Root + "//empty-scan"
			},
			want: "no service roots found",
		},
		{
			name: "missing scan root",
			setup: func(t *testing.T, pkg multiServiceTestPackage) string {
				return pkg.Root + "//missing"
			},
			want: "scan root",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dataDir, s := openTestStore(t)
			pkg := writeMultiServiceTestPackage(t, t.TempDir())
			source := tc.setup(t, pkg)
			_, err := (&Importer{DataDir: dataDir, Store: s}).ImportRecursive(context.Background(), Options{Source: source, Recursive: true, Offline: true, Build: "never"})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ImportRecursive error=%v want %q", err, tc.want)
			}
			services, err := s.ListServices(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if len(services) != 0 {
				t.Fatalf("recursive prevalidation failure committed services: %+v", services)
			}
		})
	}
}

func TestImporterImportRecursiveReimportPreservesExistingName(t *testing.T) {
	ctx := context.Background()
	dataDir, s := openTestStore(t)
	firstPkg := writeMultiServiceTestPackage(t, t.TempDir())
	secondPkg := writeMultiServiceTestPackage(t, t.TempDir())
	updateMultiServiceManifestName(t, secondPkg.Root, "vendor__alpha", "alpha-service")
	updateMultiServiceManifestName(t, secondPkg.Root, "vendor__beta", "beta-service")
	updateMultiServiceManifestName(t, secondPkg.Root, "nested/vendor__gamma", "gamma-service")
	imp := &Importer{DataDir: dataDir, Store: s}
	if _, err := imp.ImportRecursive(ctx, Options{Source: firstPkg.Root, Recursive: true, Offline: true, Build: "never"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateServiceMetadata(ctx, "alpha-service", "User Renamed Alpha"); err != nil {
		t.Fatal(err)
	}
	res, err := imp.ImportRecursive(ctx, Options{Source: secondPkg.Root, Recursive: true, Offline: true, Build: "never"})
	if err != nil {
		t.Fatal(err)
	}
	for _, svc := range res.Services {
		if svc.ID == "alpha-service" && svc.Name != "User Renamed Alpha" {
			t.Fatalf("recursive reimport did not preserve existing name: %+v", svc)
		}
		if svc.ID == "beta-service" && svc.Name != "beta-service display" {
			t.Fatalf("unexpected beta service name: %+v", svc)
		}
	}
	stored, err := s.GetService(ctx, "alpha-service")
	if err != nil {
		t.Fatal(err)
	}
	if stored.Name != "User Renamed Alpha" {
		t.Fatalf("stored name=%q want preserved user name", stored.Name)
	}
}

func TestImporterKeepsLocalExampleSDKAfterRuntimeDependencyPreparation(t *testing.T) {
	dataDir, s := openTestStore(t)
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "go.mod"), "module fixture\n", 0o644)
	if err := os.MkdirAll(filepath.Join(root, "sdk", "dist"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(root, "sdk/package.json"), `{"name":"@chaitin-ai/octobus-sdk"}`, 0o644)
	writeTestFile(t, filepath.Join(root, "sdk/dist/cli.js"), "console.log('local sdk')\n", 0o644)

	pkg := writeTestPackage(t, filepath.Join(root, "examples", "calculator"), `{"schema":"chaitin.octobus.service.v1","name":"echo-wrapper","proto":{"roots":["proto"],"files":["proto/echo.proto"]}}`)
	writeTestFile(t, filepath.Join(pkg, "package.json"), `{"name":"octobus-calculator-js","version":"1.0.0","bin":{"echo-wrapper":"bin/echo.js"},"dependencies":{"@chaitin-ai/octobus-sdk":"*"}}`, 0o644)
	if err := os.MkdirAll(filepath.Join(pkg, "node_modules", "@chaitin-ai", "octobus-sdk", "dist"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(pkg, "node_modules/@chaitin-ai/octobus-sdk/dist/cli.js"), "console.log('registry sdk')\n", 0o644)

	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Chdir(wd); err != nil {
			t.Fatalf("restore cwd: %v", err)
		}
	}()
	if err := os.Chdir(root); err != nil {
		t.Fatal(err)
	}

	res, err := (&Importer{DataDir: dataDir, Store: s}).Import(context.Background(), Options{ServiceID: "echo", Source: pkg, Offline: true})
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dataDir, "artifacts", "services", res.Service.ID, "runtime", "node_modules", "@chaitin-ai", "octobus-sdk", "dist", "cli.js"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "console.log('local sdk')\n" {
		t.Fatalf("runtime sdk was not replaced after dependency preparation: %s", got)
	}
}

func TestImporterInjectsLocalExampleSDKBeforeRuntimeDependencyPreparation(t *testing.T) {
	dataDir, s := openTestStore(t)
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "go.mod"), "module fixture\n", 0o644)
	if err := os.MkdirAll(filepath.Join(root, "sdk", "dist"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(root, "sdk/package.json"), `{"name":"@chaitin-ai/octobus-sdk"}`, 0o644)
	writeTestFile(t, filepath.Join(root, "sdk/dist/cli.js"), "console.log('local sdk')\n", 0o644)

	pkg := writeTestPackage(t, filepath.Join(root, "examples", "calculator"), `{"schema":"chaitin.octobus.service.v1","name":"echo-wrapper","proto":{"roots":["proto"],"files":["proto/echo.proto"]}}`)
	writeTestFile(t, filepath.Join(pkg, "package.json"), `{"name":"octobus-calculator-js","version":"1.0.0","bin":{"echo-wrapper":"bin/echo.js"},"dependencies":{"@chaitin-ai/octobus-sdk":"^0.4.3"}}`, 0o644)

	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Chdir(wd); err != nil {
			t.Fatalf("restore cwd: %v", err)
		}
	}()
	if err := os.Chdir(root); err != nil {
		t.Fatal(err)
	}

	res, err := (&Importer{DataDir: dataDir, Store: s}).Import(context.Background(), Options{ServiceID: "echo", Source: pkg, Offline: true})
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dataDir, "artifacts", "services", res.Service.ID, "runtime", "node_modules", "@chaitin-ai", "octobus-sdk", "dist", "cli.js"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "console.log('local sdk')\n" {
		t.Fatalf("runtime sdk was not injected before dependency preparation: %s", got)
	}
}

func TestImporterImportsDirectoryPackageWithNodeBinSymlink(t *testing.T) {
	dataDir, s := openTestStore(t)
	pkg := writeTestPackage(t, t.TempDir(), `{"schema":"chaitin.octobus.service.v1","name":"echo-wrapper","proto":{"roots":["proto"],"files":["proto/echo.proto"]}}`)
	binDir := filepath.Join(pkg, "node_modules", ".bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../package.json", filepath.Join(binDir, "echo-wrapper")); err != nil {
		t.Fatal(err)
	}

	if _, err := (&Importer{DataDir: dataDir, Store: s}).Import(context.Background(), Options{ServiceID: "echo", Source: pkg, Offline: true}); err != nil {
		t.Fatal(err)
	}
}

func TestImporterImportsOnDemandRuntimeMode(t *testing.T) {
	dataDir, s := openTestStore(t)
	pkg := writeTestPackage(t, t.TempDir(), `{"schema":"chaitin.octobus.service.v1","name":"echo-wrapper","runtime":{"mode":"on-demand","future":true},"configSchema":"config.schema.json","secretSchema":"secret.schema.json","proto":{"roots":["proto"],"files":["proto/echo.proto"]}}`)
	res, err := (&Importer{DataDir: dataDir, Store: s}).Import(context.Background(), Options{ServiceID: "echo", Source: pkg, Offline: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Service.RuntimeMode != domain.RuntimeModeOnDemand {
		t.Fatalf("runtime mode=%q", res.Service.RuntimeMode)
	}
	if !strings.Contains(string(res.Manifest.Runtime), `"future":true`) {
		t.Fatalf("runtime extension was not preserved: %s", res.Manifest.Runtime)
	}
	for _, path := range []string{
		res.Service.PackageArtifactPath,
		res.Service.DescriptorPath,
		res.Service.ConfigSchemaPath,
		res.Service.SecretSchemaPath,
		filepath.Join(dataDir, "artifacts/services/echo/package/service.json"),
		filepath.Join(dataDir, "artifacts/services/echo/runtime/service.json"),
	} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("expected on-demand artifact %s: %v", path, err)
		}
	}
}

func TestImporterRejectsInvalidRuntimeMode(t *testing.T) {
	dataDir, s := openTestStore(t)
	pkg := writeTestPackage(t, t.TempDir(), `{"schema":"chaitin.octobus.service.v1","name":"echo-wrapper","runtime":{"mode":"invalid"},"proto":{"roots":["proto"],"files":["proto/echo.proto"]}}`)
	_, err := (&Importer{DataDir: dataDir, Store: s}).Import(context.Background(), Options{ServiceID: "echo", Source: pkg, Offline: true})
	if err == nil {
		t.Fatal("expected invalid runtime mode error")
	}
	if !strings.Contains(err.Error(), "runtime.mode") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestSplitSourceServiceRoot(t *testing.T) {
	tests := []struct {
		source      string
		wantSource  string
		wantRoot    string
		wantErrText string
	}{
		{source: "./tentacle", wantSource: "./tentacle", wantRoot: "."},
		{source: "./tentacle//Hanqing_Ticket", wantSource: "./tentacle", wantRoot: "Hanqing_Ticket"},
		{source: "./tentacle//services/ticket/", wantSource: "./tentacle", wantRoot: "services/ticket"},
		{source: "./tentacle//services//ticket", wantSource: "./tentacle", wantRoot: "services/ticket"},
		{source: "npm:@scope/tentacle@1.0.0//services/ticket", wantSource: "npm:@scope/tentacle@1.0.0", wantRoot: "services/ticket"},
		{source: "npm:./tentacle//nested/vendor__gamma", wantSource: "npm:./tentacle", wantRoot: "nested/vendor__gamma"},
		{source: "./tentacle.tgz//services/../ticket", wantErrText: "must not contain .."},
		{source: "./tentacle.tgz///abs", wantErrText: "must be relative"},
		{source: "./tentacle.tgz//", wantErrText: "must not be empty"},
		{source: "//svc", wantErrText: "source is required"},
		{source: "https://github.com/acme/tentacle.git//svc@main", wantSource: "https://github.com/acme/tentacle.git//svc@main", wantRoot: "."},
		{source: "ssh://github.com/acme/tentacle.git//svc", wantSource: "ssh://github.com/acme/tentacle.git//svc", wantRoot: "."},
	}
	for _, tc := range tests {
		t.Run(tc.source, func(t *testing.T) {
			gotSource, gotRoot, err := splitSourceServiceRoot(tc.source)
			if tc.wantErrText != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErrText) {
					t.Fatalf("expected error containing %q, got %v", tc.wantErrText, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if gotSource != tc.wantSource || gotRoot != tc.wantRoot {
				t.Fatalf("split source=%q root=%q, want source=%q root=%q", gotSource, gotRoot, tc.wantSource, tc.wantRoot)
			}
		})
	}
}

func TestDiscoverServiceRoots(t *testing.T) {
	pkg := writeMultiServiceTestPackage(t, t.TempDir())
	roots, err := discoverServiceRoots(pkg.Root, ".")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"nested/vendor__gamma", "vendor__alpha", "vendor__beta"}
	if strings.Join(roots, ",") != strings.Join(want, ",") {
		t.Fatalf("discoverServiceRoots(.)=%v want %v", roots, want)
	}
	roots, err = discoverServiceRoots(pkg.Root, "")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(roots, ",") != strings.Join(want, ",") {
		t.Fatalf("discoverServiceRoots(empty)=%v want %v", roots, want)
	}
}

func TestDiscoverServiceRootsScanRoot(t *testing.T) {
	pkg := writeMultiServiceTestPackage(t, t.TempDir())
	roots, err := discoverServiceRoots(pkg.Root, "nested")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"nested/vendor__gamma"}
	if strings.Join(roots, ",") != strings.Join(want, ",") {
		t.Fatalf("discoverServiceRoots(nested)=%v want %v", roots, want)
	}
}

func TestDiscoverServiceRootsStopsAtRootService(t *testing.T) {
	root := t.TempDir()
	writeTestPackage(t, root, `{"schema":"chaitin.octobus.service.v1","name":"echo-wrapper","proto":{"roots":["proto"],"files":["proto/echo.proto"]}}`)
	writeMultiServiceRoot(t, root, multiServiceTestService{ServiceRoot: "nested/vendor__gamma", ID: "gamma-service", NodeEntry: "bin/gamma-service.js", MethodFull: "gamma.v1.GammaService/Call"})
	roots, err := discoverServiceRoots(root, ".")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"."}
	if strings.Join(roots, ",") != strings.Join(want, ",") {
		t.Fatalf("discoverServiceRoots(root service)=%v want %v", roots, want)
	}
}

func TestDiscoverServiceRootsErrors(t *testing.T) {
	pkg := writeMultiServiceTestPackage(t, t.TempDir())
	writeTestFile(t, filepath.Join(pkg.Root, "plain-file"), "fixture", 0o644)
	tests := []struct {
		name     string
		scanRoot string
		want     string
	}{
		{name: "missing", scanRoot: "missing", want: "scan root"},
		{name: "file", scanRoot: "plain-file", want: "is not a directory"},
		{name: "empty", scanRoot: "plain-dir", want: "no service roots found"},
		{name: "invalid", scanRoot: "../outside", want: "must stay inside package"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := discoverServiceRoots(pkg.Root, tc.scanRoot)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("discoverServiceRoots(%q) error=%v want %q", tc.scanRoot, err, tc.want)
			}
		})
	}
}

func TestImporterUsesDisplayNameByDefault(t *testing.T) {
	dataDir, s := openTestStore(t)
	pkg := writeTestPackage(t, t.TempDir(), `{"schema":"chaitin.octobus.service.v1","name":"echo-wrapper","displayName":"Echo Wrapper","proto":{"roots":["proto"],"files":["proto/echo.proto"]}}`)

	res, err := (&Importer{DataDir: dataDir, Store: s}).Import(context.Background(), Options{ServiceID: "echo", Source: pkg, Offline: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Service.Name != "Echo Wrapper" {
		t.Fatalf("expected display name, got %q", res.Service.Name)
	}
}

func TestImporterCommandLineNameOverridesManifestName(t *testing.T) {
	dataDir, s := openTestStore(t)
	pkg := writeTestPackage(t, t.TempDir(), `{"schema":"chaitin.octobus.service.v1","name":"echo-wrapper","displayName":"Echo Wrapper","proto":{"roots":["proto"],"files":["proto/echo.proto"]}}`)

	res, err := (&Importer{DataDir: dataDir, Store: s}).Import(context.Background(), Options{ServiceID: "echo", Name: "Custom Echo", Source: pkg, Offline: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Service.Name != "Custom Echo" {
		t.Fatalf("expected override name, got %q", res.Service.Name)
	}
}

func TestImporterReimportPreservesExistingNameWithoutOverride(t *testing.T) {
	ctx := context.Background()
	dataDir, s := openTestStore(t)
	firstPkg := writeTestPackage(t, filepath.Join(t.TempDir(), "first"), `{"schema":"chaitin.octobus.service.v1","name":"echo-wrapper","displayName":"Echo Wrapper","proto":{"roots":["proto"],"files":["proto/echo.proto"]}}`)
	secondPkg := writeTestPackage(t, filepath.Join(t.TempDir(), "second"), `{"schema":"chaitin.octobus.service.v1","name":"echo-wrapper-v2","displayName":"Echo Wrapper V2","proto":{"roots":["proto"],"files":["proto/echo.proto"]}}`)
	imp := &Importer{DataDir: dataDir, Store: s}

	if _, err := imp.Import(ctx, Options{ServiceID: "echo", Source: firstPkg, Offline: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateServiceMetadata(ctx, "echo", "User Renamed Echo"); err != nil {
		t.Fatal(err)
	}
	res, err := imp.Import(ctx, Options{ServiceID: "echo", Source: secondPkg, Offline: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Service.Name != "User Renamed Echo" {
		t.Fatalf("expected existing name to be preserved, got %q", res.Service.Name)
	}
}

func TestImporterReimportWithNameOverridesExistingName(t *testing.T) {
	ctx := context.Background()
	dataDir, s := openTestStore(t)
	pkg := writeTestPackage(t, t.TempDir(), `{"schema":"chaitin.octobus.service.v1","name":"echo-wrapper","displayName":"Echo Wrapper","proto":{"roots":["proto"],"files":["proto/echo.proto"]}}`)
	imp := &Importer{DataDir: dataDir, Store: s}

	if _, err := imp.Import(ctx, Options{ServiceID: "echo", Source: pkg, Offline: true}); err != nil {
		t.Fatal(err)
	}
	res, err := imp.Import(ctx, Options{ServiceID: "echo", Name: "Explicit Echo", Source: pkg, Offline: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Service.Name != "Explicit Echo" {
		t.Fatalf("expected explicit name override, got %q", res.Service.Name)
	}
}

func TestImporterRollsBackServiceDirWhenStoreCommitFails(t *testing.T) {
	ctx := context.Background()
	dataDir, s := openTestStore(t)
	firstPkg := writeTestPackage(t, filepath.Join(t.TempDir(), "first"), `{"schema":"chaitin.octobus.service.v1","name":"echo-wrapper","proto":{"roots":["proto"],"files":["proto/echo.proto"]}}`)
	imp := &Importer{DataDir: dataDir, Store: s}
	// Build "never" keeps node_modules out of the picture, but the runtime tree
	// is still shared, so package/ is a symlink into artifacts/runtimes. The
	// marker has to live somewhere the rollback actually swaps, otherwise it
	// lands in the shared tree and the assertion below passes without proving
	// anything.
	if _, err := imp.Import(ctx, Options{ServiceID: "echo", Source: firstPkg, Build: "never", Offline: true}); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dataDir, "artifacts/services/echo/rollback-marker.txt")
	writeTestFile(t, marker, "old", 0o644)

	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	secondStore, err := store.Open(filepath.Join(dataDir, "octobus.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := secondStore.Close(); err != nil {
		t.Fatal(err)
	}
	secondPkg := writeTestPackage(t, filepath.Join(t.TempDir(), "second"), `{"schema":"chaitin.octobus.service.v1","name":"echo-wrapper-v2","proto":{"roots":["proto"],"files":["proto/echo.proto"]}}`)
	_, err = (&Importer{DataDir: dataDir, Store: secondStore}).Import(ctx, Options{ServiceID: "echo", Source: secondPkg, Build: "never", Offline: true})
	if err == nil {
		t.Fatal("expected closed store import error")
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("old service directory was not restored: %v", err)
	}
}

func TestImporterRejectsManifestID(t *testing.T) {
	dataDir, s := openTestStore(t)
	pkg := writeTestPackage(t, t.TempDir(), `{"schema":"chaitin.octobus.service.v1","id":"echo-from-manifest","name":"echo-wrapper","proto":{"roots":["proto"],"files":["proto/echo.proto"]}}`)

	_, err := (&Importer{DataDir: dataDir, Store: s}).Import(context.Background(), Options{ServiceID: "echo", Source: pkg, Offline: true})
	if err == nil {
		t.Fatal("expected manifest id error")
	}
	if !strings.Contains(err.Error(), "must not define id") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestImporterRejectsManifestEntry(t *testing.T) {
	dataDir, s := openTestStore(t)
	pkg := writeTestPackage(t, t.TempDir(), `{"schema":"chaitin.octobus.service.v1","name":"echo-wrapper","entry":"bin/echo.js","proto":{"roots":["proto"],"files":["proto/echo.proto"]}}`)
	_, err := (&Importer{DataDir: dataDir, Store: s}).Import(context.Background(), Options{ServiceID: "echo", Source: pkg, Offline: true})
	if err == nil || !strings.Contains(err.Error(), "must not define entry") {
		t.Fatalf("expected manifest entry error, got %v", err)
	}
}

func TestImporterRejectsInvalidPackageBin(t *testing.T) {
	tests := []struct {
		name        string
		packageJSON string
		want        string
	}{
		{name: "missing", packageJSON: `{"name":"echo-wrapper","version":"1.0.0"}`, want: "bin is required"},
		{name: "multi missing service bin", packageJSON: `{"name":"echo-wrapper","version":"1.0.0","bin":{"a":"bin/a.js","b":"bin/b.js"}}`, want: `missing entry for service "echo-wrapper"`},
		{name: "absolute", packageJSON: `{"name":"echo-wrapper","version":"1.0.0","bin":"/bin/echo"}`, want: "relative"},
		{name: "missing target", packageJSON: `{"name":"echo-wrapper","version":"1.0.0","bin":"bin/missing.js"}`, want: "does not exist"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dataDir, s := openTestStore(t)
			pkg := writeTestPackage(t, t.TempDir(), `{"schema":"chaitin.octobus.service.v1","name":"echo-wrapper","proto":{"roots":["proto"],"files":["proto/echo.proto"]}}`)
			writeTestFile(t, filepath.Join(pkg, "package.json"), tc.packageJSON, 0o644)
			_, err := (&Importer{DataDir: dataDir, Store: s}).Import(context.Background(), Options{ServiceID: "echo", Source: pkg, Offline: true})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected %q error, got %v", tc.want, err)
			}
		})
	}
}

func TestImporterRejectsIntermediateImportFailures(t *testing.T) {
	tests := []struct {
		name string
		edit func(string)
		want string
	}{
		{
			name: "missing manifest",
			edit: func(pkg string) {
				if err := os.Remove(filepath.Join(pkg, "service.json")); err != nil {
					t.Fatal(err)
				}
			},
			want: "service.json",
		},
		{
			name: "invalid manifest json",
			edit: func(pkg string) {
				writeTestFile(t, filepath.Join(pkg, "service.json"), `{`, 0o644)
			},
			want: "unexpected end",
		},
		{
			name: "invalid runtime mode",
			edit: func(pkg string) {
				writeTestFile(t, filepath.Join(pkg, "service.json"), `{"schema":"chaitin.octobus.service.v1","name":"echo-wrapper","runtime":{"mode":"bad"},"proto":{"roots":["proto"],"files":["proto/echo.proto"]}}`, 0o644)
			},
			want: "invalid runtime.mode",
		},
		{
			name: "missing proto",
			edit: func(pkg string) {
				if err := os.Remove(filepath.Join(pkg, "proto/echo.proto")); err != nil {
					t.Fatal(err)
				}
			},
			want: "compile proto descriptor",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dataDir, s := openTestStore(t)
			pkg := writeTestPackage(t, t.TempDir(), `{"schema":"chaitin.octobus.service.v1","name":"echo-wrapper","proto":{"roots":["proto"],"files":["proto/echo.proto"]}}`)
			tc.edit(pkg)
			_, err := (&Importer{DataDir: dataDir, Store: s}).Import(context.Background(), Options{ServiceID: "echo", Source: pkg, Offline: true})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected %q error, got %v", tc.want, err)
			}
		})
	}
}

func TestImporterRejectsConfigSchemaOutsidePackage(t *testing.T) {
	dataDir, s := openTestStore(t)
	pkg := writeTestPackage(t, t.TempDir(), `{"schema":"chaitin.octobus.service.v1","name":"echo-wrapper","configSchema":"../schema.json","proto":{"roots":["proto"],"files":["proto/echo.proto"]}}`)
	_, err := (&Importer{DataDir: dataDir, Store: s}).Import(context.Background(), Options{ServiceID: "echo", Source: pkg, Offline: true})
	if err == nil || !strings.Contains(err.Error(), "configSchema") {
		t.Fatalf("expected configSchema path error, got %v", err)
	}
}

func TestImporterRejectsSecretSchemaOutsidePackage(t *testing.T) {
	dataDir, s := openTestStore(t)
	pkg := writeTestPackage(t, t.TempDir(), `{"schema":"chaitin.octobus.service.v1","name":"echo-wrapper","secretSchema":"../schema.json","proto":{"roots":["proto"],"files":["proto/echo.proto"]}}`)
	_, err := (&Importer{DataDir: dataDir, Store: s}).Import(context.Background(), Options{ServiceID: "echo", Source: pkg, Offline: true})
	if err == nil || !strings.Contains(err.Error(), "secretSchema") {
		t.Fatalf("expected secretSchema path error, got %v", err)
	}
}

func TestImporterRejectsMissingSchemaFilesAfterPackaging(t *testing.T) {
	tests := []struct {
		name     string
		manifest string
		want     string
	}{
		{
			name:     "config",
			manifest: `{"schema":"chaitin.octobus.service.v1","name":"echo-wrapper","configSchema":"missing-config.schema.json","proto":{"roots":["proto"],"files":["proto/echo.proto"]}}`,
			want:     "configSchema",
		},
		{
			name:     "secret",
			manifest: `{"schema":"chaitin.octobus.service.v1","name":"echo-wrapper","secretSchema":"missing-secret.schema.json","proto":{"roots":["proto"],"files":["proto/echo.proto"]}}`,
			want:     "secretSchema",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dataDir, s := openTestStore(t)
			pkg := writeTestPackage(t, t.TempDir(), tc.manifest)
			_, err := (&Importer{DataDir: dataDir, Store: s}).Import(context.Background(), Options{ServiceID: "echo", Source: pkg, Offline: true})
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "does not exist") {
				t.Fatalf("expected missing %s error, got %v", tc.want, err)
			}
		})
	}
}

func TestImporterBuildsSourcePackageWithNpmPack(t *testing.T) {
	if _, err := exec.LookPath("npm"); err != nil {
		t.Skip("npm not installed")
	}
	dataDir, s := openTestStore(t)
	pkg := writeTestPackage(t, t.TempDir(), `{"schema":"chaitin.octobus.service.v1","name":"echo-wrapper","proto":{"roots":["proto"],"files":["proto/echo.proto"]}}`)
	if err := os.Remove(filepath.Join(pkg, "bin/echo.js")); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(pkg, "package.json"), `{"name":"echo-wrapper","version":"1.0.0","bin":{"echo-wrapper":"bin/echo.js"},"scripts":{"build":"mkdir -p bin && printf '#!/bin/sh\n' > bin/echo.js"}}`, 0o644)

	res, err := (&Importer{DataDir: dataDir, Store: s}).Import(context.Background(), Options{ServiceID: "echo", Source: pkg, Build: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "artifacts/services/echo/package/bin/echo.js")); err != nil {
		t.Fatalf("built package entry missing: %v", err)
	}
	if filepath.Base(res.Service.PackageArtifactPath) == "package.tgz" {
		t.Fatalf("expected npm-packed artifact name, got %s", res.Service.PackageArtifactPath)
	}
}

func TestImporterPacksBuiltLocalDirectoryWithNpmPack(t *testing.T) {
	if _, err := exec.LookPath("npm"); err != nil {
		t.Skip("npm not installed")
	}
	dataDir, s := openTestStore(t)
	pkg := writeTestPackage(t, t.TempDir(), `{"schema":"chaitin.octobus.service.v1","name":"echo-wrapper","proto":{"roots":["proto"],"files":["proto/echo.proto"]}}`)
	writeTestFile(t, filepath.Join(pkg, ".npmignore"), "ignored.txt\n", 0o644)
	writeTestFile(t, filepath.Join(pkg, "ignored.txt"), "not packaged\n", 0o644)

	res, err := (&Importer{DataDir: dataDir, Store: s}).Import(context.Background(), Options{ServiceID: "echo", Source: pkg, Build: "never", Offline: true})
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(res.Service.PackageArtifactPath) == "package.tgz" {
		t.Fatalf("expected npm-packed artifact name, got %s", res.Service.PackageArtifactPath)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "artifacts/services/echo/package/ignored.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected npm ignore rules to omit ignored.txt, stat err=%v", err)
	}
}

func TestImporterImportsLocalDirectoryThroughNPMSource(t *testing.T) {
	if _, err := exec.LookPath("npm"); err != nil {
		t.Skip("npm not installed")
	}
	dataDir, s := openTestStore(t)
	pkg := writeTestPackage(t, t.TempDir(), `{"schema":"chaitin.octobus.service.v1","name":"echo-wrapper","proto":{"roots":["proto"],"files":["proto/echo.proto"]}}`)

	res, err := (&Importer{DataDir: dataDir, Store: s}).Import(context.Background(), Options{ServiceID: "echo", Source: "npm:" + pkg, Offline: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Service.ID != "echo" || res.Service.PackageSHA256 == "" || res.Service.PackageSource != "npm:"+pkg {
		t.Fatalf("unexpected npm import result: %+v", res.Service)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "artifacts/services/echo/package/service.json")); err != nil {
		t.Fatalf("npm package was not unpacked into service artifact dir: %v", err)
	}
}

func TestImporterRejectsEarlyInvalidOptions(t *testing.T) {
	if _, err := (&Importer{}).Import(context.Background(), Options{ServiceID: "echo", Source: "fixture"}); err == nil || !strings.Contains(err.Error(), "store is required") {
		t.Fatalf("expected missing store error, got %v", err)
	}
	dataDir, s := openTestStore(t)
	imp := &Importer{DataDir: dataDir, Store: s}
	if _, err := imp.Import(context.Background(), Options{ServiceID: "bad/id", Source: "fixture"}); err == nil || !strings.Contains(err.Error(), "service id") {
		t.Fatalf("expected invalid id error, got %v", err)
	}
	if _, err := imp.Import(context.Background(), Options{ServiceID: "echo"}); err == nil || !strings.Contains(err.Error(), "source is required") {
		t.Fatalf("expected missing source error, got %v", err)
	}
	pkg := writeTestPackage(t, t.TempDir(), `{"schema":"chaitin.octobus.service.v1","name":"echo-wrapper","proto":{"roots":["proto"],"files":["proto/echo.proto"]}}`)
	if _, err := imp.Import(context.Background(), Options{ServiceID: "echo", Source: pkg, Build: "sometimes", Offline: true}); err == nil || !strings.Contains(err.Error(), "invalid build policy") {
		t.Fatalf("expected invalid build policy error, got %v", err)
	}
}

func TestPrepareSourceFileArchives(t *testing.T) {
	dataDir, s := openTestStore(t)
	imp := &Importer{DataDir: dataDir, Store: s}
	pkg := writeTestPackage(t, t.TempDir(), `{"schema":"chaitin.octobus.service.v1","name":"echo-wrapper","proto":{"roots":["proto"],"files":["proto/echo.proto"]}}`)

	tgz := filepath.Join(t.TempDir(), "package.tar.gz")
	writeTarGzPackage(t, tgz, pkg)
	prepared, err := imp.prepareSource(context.Background(), Options{Source: tgz}, filepath.Join(t.TempDir(), "tgz-staging"))
	if err != nil {
		t.Fatal(err)
	}
	if prepared.BuildAllowed || filepath.Base(prepared.ArtifactPath) != "package.tgz" {
		t.Fatalf("unexpected tgz prepared source: %+v", prepared)
	}
	if _, err := os.Stat(filepath.Join(prepared.PackageDir, "service.json")); err != nil {
		t.Fatalf("tgz package was not normalized: %v", err)
	}

	zipPath := filepath.Join(t.TempDir(), "package.zip")
	writeZipPackage(t, zipPath, pkg)
	prepared, err = imp.prepareSource(context.Background(), Options{Source: zipPath}, filepath.Join(t.TempDir(), "zip-staging"))
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(prepared.ArtifactPath) != "package.zip" {
		t.Fatalf("unexpected zip artifact path: %+v", prepared)
	}
	if _, err := os.Stat(filepath.Join(prepared.PackageDir, "service.json")); err != nil {
		t.Fatalf("zip package was not extracted: %v", err)
	}
}

func TestPrepareUploadedSourceDirectory(t *testing.T) {
	dataDir, s := openTestStore(t)
	imp := &Importer{DataDir: dataDir, Store: s}
	pkg := writeTestPackage(t, t.TempDir(), `{"schema":"chaitin.octobus.service.v1","name":"echo-wrapper","proto":{"roots":["proto"],"files":["proto/echo.proto"]}}`)
	uploadPath := filepath.Join(t.TempDir(), "client-dir.tgz")
	if err := tarGzDir(pkg, uploadPath); err != nil {
		t.Fatal(err)
	}

	prepared, err := imp.prepareSource(context.Background(), Options{
		Source: "client-upload:client-dir",
		Upload: &UploadedSource{
			Kind:          UploadKindDirectory,
			Path:          uploadPath,
			DisplaySource: "client-upload:client-dir",
		},
	}, filepath.Join(t.TempDir(), "upload-dir-staging"))
	if err != nil {
		t.Fatal(err)
	}
	wantSHA, err := hashFile(uploadPath)
	if err != nil {
		t.Fatal(err)
	}
	if !prepared.BuildAllowed || prepared.PackageSource != "client-upload:client-dir" || prepared.ServiceRoot != "." || prepared.PackageSHA256 != wantSHA {
		t.Fatalf("unexpected uploaded directory prepared source: %+v", prepared)
	}
	if filepath.Base(prepared.ArtifactPath) != "package.tgz" || prepared.ArtifactPath == uploadPath {
		t.Fatalf("uploaded directory artifact path not staged: %+v", prepared)
	}
	if strings.Contains(prepared.PackageSource, uploadPath) {
		t.Fatalf("uploaded directory package source leaked upload path: %+v", prepared)
	}
	if _, err := os.Stat(filepath.Join(prepared.PackageDir, "service.json")); err != nil {
		t.Fatalf("uploaded directory package root missing service.json: %v", err)
	}
}

func TestPrepareUploadedSourceArchives(t *testing.T) {
	dataDir, s := openTestStore(t)
	imp := &Importer{DataDir: dataDir, Store: s}
	pkg := writeTestPackage(t, t.TempDir(), `{"schema":"chaitin.octobus.service.v1","name":"echo-wrapper","proto":{"roots":["proto"],"files":["proto/echo.proto"]}}`)

	tgz := filepath.Join(t.TempDir(), "client-package.tar.gz")
	writeTarGzPackage(t, tgz, pkg)
	prepared, err := imp.prepareSource(context.Background(), Options{
		Source: "client-upload:client-package.tar.gz",
		Upload: &UploadedSource{Kind: UploadKindArchive, Path: tgz},
	}, filepath.Join(t.TempDir(), "upload-tgz-staging"))
	if err != nil {
		t.Fatal(err)
	}
	if prepared.BuildAllowed || filepath.Base(prepared.ArtifactPath) != "package.tgz" || prepared.PackageSource != "client-upload:client-package.tar.gz" {
		t.Fatalf("unexpected uploaded tgz prepared source: %+v", prepared)
	}
	if _, err := os.Stat(filepath.Join(prepared.PackageDir, "service.json")); err != nil {
		t.Fatalf("uploaded tgz package was not normalized: %v", err)
	}

	zipPath := filepath.Join(t.TempDir(), "client-package.zip")
	writeZipPackage(t, zipPath, pkg)
	prepared, err = imp.prepareSource(context.Background(), Options{
		Source: "client-upload:client-package.zip",
		Upload: &UploadedSource{Kind: UploadKindArchive, Path: zipPath},
	}, filepath.Join(t.TempDir(), "upload-zip-staging"))
	if err != nil {
		t.Fatal(err)
	}
	if prepared.BuildAllowed || filepath.Base(prepared.ArtifactPath) != "package.zip" || prepared.PackageSource != "client-upload:client-package.zip" {
		t.Fatalf("unexpected uploaded zip prepared source: %+v", prepared)
	}
	if _, err := os.Stat(filepath.Join(prepared.PackageDir, "service.json")); err != nil {
		t.Fatalf("uploaded zip package was not normalized: %v", err)
	}
}

func TestImporterRejectsBuildAlwaysForUploadedArchive(t *testing.T) {
	dataDir, s := openTestStore(t)
	pkg := writeTestPackage(t, t.TempDir(), `{"schema":"chaitin.octobus.service.v1","name":"echo-wrapper","proto":{"roots":["proto"],"files":["proto/echo.proto"]}}`)
	zipPath := filepath.Join(t.TempDir(), "client-package.zip")
	writeZipPackage(t, zipPath, pkg)

	_, err := (&Importer{DataDir: dataDir, Store: s}).Import(context.Background(), Options{
		ServiceID: "echo",
		Source:    "client-upload:client-package.zip",
		Upload:    &UploadedSource{Kind: UploadKindArchive, Path: zipPath},
		Build:     "always",
		Offline:   true,
	})
	if err == nil || !strings.Contains(err.Error(), "--build=always is only supported") {
		t.Fatalf("expected uploaded archive build=always error, got %v", err)
	}
	if _, err := s.GetService(context.Background(), "echo"); err == nil {
		t.Fatal("service was committed after uploaded archive build=always failure")
	}
}

func TestImporterKeepsUploadedZipEntryExecutable(t *testing.T) {
	dataDir, s := openTestStore(t)
	pkg := writeTestPackage(t, t.TempDir(), `{"schema":"chaitin.octobus.service.v1","name":"echo-wrapper","proto":{"roots":["proto"],"files":["proto/echo.proto"]}}`)
	zipPath := filepath.Join(t.TempDir(), "client-package.zip")
	// MS-DOS creator host with Unix modes recorded.
	writeZipPackageWithCreatorHost(t, zipPath, pkg, 0)

	res, err := (&Importer{DataDir: dataDir, Store: s}).Import(context.Background(), Options{
		ServiceID: "echo",
		Source:    "client-upload:client-package.zip",
		Upload:    &UploadedSource{Kind: UploadKindArchive, Path: zipPath},
		Offline:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"package", "runtime"} {
		entry := filepath.Join(dataDir, "artifacts", "services", "echo", name, filepath.FromSlash(res.Service.NodeEntry))
		info, err := os.Stat(entry)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm()&0o100 == 0 {
			t.Fatalf("%s entry is not executable: mode %v", name, info.Mode().Perm())
		}
	}
}

func TestPrepareUploadedSourceNPMLocal(t *testing.T) {
	dataDir, s := openTestStore(t)
	imp := &Importer{DataDir: dataDir, Store: s}
	pkg := writeTestPackage(t, t.TempDir(), `{"schema":"chaitin.octobus.service.v1","name":"echo-wrapper","proto":{"roots":["proto"],"files":["proto/echo.proto"]}}`)

	dirUpload := filepath.Join(t.TempDir(), "npm-local-dir.tgz")
	if err := tarGzDir(pkg, dirUpload); err != nil {
		t.Fatal(err)
	}
	prepared, err := imp.prepareSource(context.Background(), Options{
		Source: "client-upload:npm-local-dir",
		Upload: &UploadedSource{Kind: UploadKindNPMLocal, Path: dirUpload},
	}, filepath.Join(t.TempDir(), "npm-local-dir-staging"))
	if err != nil {
		t.Fatal(err)
	}
	if !prepared.BuildAllowed || prepared.PackageSource != "client-upload:npm-local-dir" {
		t.Fatalf("unexpected npm-local directory prepared source: %+v", prepared)
	}

	zipPath := filepath.Join(t.TempDir(), "npm-local-archive.zip")
	writeZipPackage(t, zipPath, pkg)
	prepared, err = imp.prepareSource(context.Background(), Options{
		Source: "client-upload:npm-local-archive.zip",
		Upload: &UploadedSource{Kind: UploadKindNPMLocal, Path: zipPath},
	}, filepath.Join(t.TempDir(), "npm-local-archive-staging"))
	if err != nil {
		t.Fatal(err)
	}
	if prepared.BuildAllowed || prepared.PackageSource != "client-upload:npm-local-archive.zip" || filepath.Base(prepared.ArtifactPath) != "package.zip" {
		t.Fatalf("unexpected npm-local archive prepared source: %+v", prepared)
	}
}

func TestPrepareSourceRemoteArchives(t *testing.T) {
	dataDir, s := openTestStore(t)
	imp := &Importer{DataDir: dataDir, Store: s}
	pkg := writeTestPackage(t, t.TempDir(), `{"schema":"chaitin.octobus.service.v1","name":"echo-wrapper","proto":{"roots":["proto"],"files":["proto/echo.proto"]}}`)

	tgz := filepath.Join(t.TempDir(), "package.tgz")
	writeTarGzPackage(t, tgz, pkg)
	zipPath := filepath.Join(t.TempDir(), "package.zip")
	writeZipPackage(t, zipPath, pkg)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/package.tgz":
			http.ServeFile(w, r, tgz)
		case "/package.zip":
			http.ServeFile(w, r, zipPath)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	prepared, err := imp.prepareSource(context.Background(), Options{Source: server.URL + "/package.tgz?X-Amz-Signature=test"}, filepath.Join(t.TempDir(), "remote-tgz-staging"))
	if err != nil {
		t.Fatal(err)
	}
	if prepared.BuildAllowed || filepath.Base(prepared.ArtifactPath) != "package.tgz" || prepared.PackageSource != server.URL+"/package.tgz" {
		t.Fatalf("unexpected remote tgz prepared source: %+v", prepared)
	}
	if _, err := os.Stat(filepath.Join(prepared.PackageDir, "service.json")); err != nil {
		t.Fatalf("remote tgz package was not extracted: %v", err)
	}

	prepared, err = imp.prepareSource(context.Background(), Options{Source: server.URL + "/package.zip"}, filepath.Join(t.TempDir(), "remote-zip-staging"))
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(prepared.ArtifactPath) != "package.zip" {
		t.Fatalf("unexpected remote zip artifact path: %+v", prepared)
	}
	if _, err := os.Stat(filepath.Join(prepared.PackageDir, "service.json")); err != nil {
		t.Fatalf("remote zip package was not extracted: %v", err)
	}
}

func TestPrepareSourceRemoteArchiveErrorsRedactSignedURL(t *testing.T) {
	dataDir, s := openTestStore(t)
	imp := &Importer{DataDir: dataDir, Store: s}
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()

	source := server.URL + "/missing.zip?X-Amz-Signature=secret"
	_, err := imp.prepareSource(context.Background(), Options{Source: source}, filepath.Join(t.TempDir(), "remote-error-staging"))
	if err == nil {
		t.Fatal("expected remote archive download error")
	}
	if strings.Contains(err.Error(), "X-Amz-Signature") || strings.Contains(err.Error(), "secret") {
		t.Fatalf("remote archive error leaked signed URL: %v", err)
	}
	if !strings.Contains(err.Error(), server.URL+"/missing.zip") {
		t.Fatalf("remote archive error lost useful source context: %v", err)
	}
}

func TestArchiveExtractorsRejectUnsafePaths(t *testing.T) {
	tgz := filepath.Join(t.TempDir(), "unsafe.tgz")
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "../escape.txt", Mode: 0o644, Size: int64(len("x"))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tgz, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := untarGz(tgz, t.TempDir()); err == nil || !strings.Contains(err.Error(), "unsafe archive path") {
		t.Fatalf("expected unsafe tar path error, got %v", err)
	}

	zipPath := filepath.Join(t.TempDir(), "unsafe.zip")
	out, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(out)
	w, err := zw.Create("../escape.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	if err := unzip(zipPath, t.TempDir()); err == nil || !strings.Contains(err.Error(), "unsafe archive path") {
		t.Fatalf("expected unsafe zip path error, got %v", err)
	}
}

func TestBuildSourcePackagePoliciesAndHelpers(t *testing.T) {
	ctx := context.Background()
	pkg := writeTestPackage(t, t.TempDir(), `{"schema":"chaitin.octobus.service.v1","name":"echo-wrapper","proto":{"roots":["proto"],"files":["proto/echo.proto"]}}`)
	prepared := preparedSource{ArtifactPath: filepath.Join(pkg, "package.tgz"), PackageDir: pkg}
	writeTestFile(t, prepared.ArtifactPath, "artifact", 0o644)
	if got, err := buildSourcePackage(ctx, prepared, t.TempDir(), BuildAlways, true); err == nil || !strings.Contains(err.Error(), "only supported") || got.PackageDir != "" {
		t.Fatalf("expected non-buildable build=always error, got prepared=%+v err=%v", got, err)
	}
	got, err := buildSourcePackage(ctx, prepared, t.TempDir(), BuildAuto, true)
	if err != nil {
		t.Fatal(err)
	}
	if got.PackageDir != pkg {
		t.Fatalf("non-buildable source should be returned unchanged: %+v", got)
	}

	buildable := preparedSource{ArtifactPath: filepath.Join(pkg, "package.tgz"), PackageDir: pkg, BuildAllowed: true}
	if err := os.Remove(filepath.Join(pkg, "bin/echo.js")); err != nil {
		t.Fatal(err)
	}
	if _, err := buildSourcePackage(ctx, buildable, t.TempDir(), BuildNever, true); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("expected missing bin error, got %v", err)
	}
	writeTestFile(t, filepath.Join(pkg, "package.json"), `{"name":"echo-wrapper","version":"1.0.0","bin":{"echo-wrapper":"bin/echo.js"},"scripts":{}}`, 0o644)
	if _, err := buildSourcePackage(ctx, buildable, t.TempDir(), BuildAlways, true); err == nil || !strings.Contains(err.Error(), "requires package.json scripts") {
		t.Fatalf("expected missing build script error, got %v", err)
	}

	if got := selectBuildScript(map[string]string{"build": "build", "prepare": "prepare", "prepack": "prepack"}); got != "prepack" {
		t.Fatalf("selected build script %q", got)
	}
	if got := selectBuildScript(map[string]string{"build": "build"}); got != "build" {
		t.Fatalf("selected build script %q", got)
	}
	if got := selectBuildScript(nil); got != "" {
		t.Fatalf("selected build script %q", got)
	}
}

func TestBuildSourcePackageAutoPacksExistingEntry(t *testing.T) {
	if _, err := exec.LookPath("npm"); err != nil {
		t.Skip("npm not installed")
	}
	ctx := context.Background()
	pkg := writeTestPackage(t, t.TempDir(), `{"schema":"chaitin.octobus.service.v1","name":"echo-wrapper","proto":{"roots":["proto"],"files":["proto/echo.proto"]}}`)
	prepared := preparedSource{ArtifactPath: filepath.Join(pkg, "package.tgz"), PackageDir: pkg, BuildAllowed: true}
	writeTestFile(t, prepared.ArtifactPath, "artifact", 0o644)

	got, err := buildSourcePackage(ctx, prepared, t.TempDir(), BuildAuto, true)
	if err != nil {
		t.Fatal(err)
	}
	if got.ArtifactPath == prepared.ArtifactPath || got.PackageSHA256 == "" {
		t.Fatalf("package was not repacked: %+v", got)
	}
	if _, err := os.Stat(filepath.Join(got.PackageDir, "service.json")); err != nil {
		t.Fatalf("packed package was not extracted: %v", err)
	}
}

func TestPackageRuntimeDependencyHelpers(t *testing.T) {
	dir := t.TempDir()
	if err := prepareRuntime(context.Background(), dir, true, false); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(dir, "package.json"), `{"dependencies":{"left-pad":"1.3.0","local":"file:local-pkg"}}`, 0o644)
	if packageLocalFileDependenciesAvailable(dir) {
		t.Fatal("missing local file dependency should not be available")
	}
	if err := os.MkdirAll(filepath.Join(dir, "local-pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !packageLocalFileDependenciesAvailable(dir) {
		t.Fatal("existing local file dependency should be available")
	}
	if runtimeDependenciesInstalled(dir) {
		t.Fatal("dependencies should not be installed yet")
	}
	if err := os.MkdirAll(filepath.Join(dir, "node_modules", "left-pad"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "node_modules", "local"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !runtimeDependenciesInstalled(dir) {
		t.Fatal("dependencies should be detected as installed")
	}

	noDeps := t.TempDir()
	writeTestFile(t, filepath.Join(noDeps, "package.json"), `{}`, 0o644)
	if runtimeDependenciesInstalled(noDeps) {
		t.Fatal("empty dependencies without node_modules should not be installed")
	}
	if err := os.Mkdir(filepath.Join(noDeps, "node_modules"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !runtimeDependenciesInstalled(noDeps) {
		t.Fatal("empty dependencies with node_modules should be installed")
	}
	writeTestFile(t, filepath.Join(dir, "package.json"), `{"dependencies":{"bad":"file:../outside"}}`, 0o644)
	if packageLocalFileDependenciesAvailable(dir) {
		t.Fatal("escaping local file dependency should not be available")
	}
	writeTestFile(t, filepath.Join(dir, "package.json"), `{`, 0o644)
	if _, err := packageDependencies(dir); err == nil {
		t.Fatal("expected invalid package.json dependency error")
	}
	writeTestFile(t, filepath.Join(dir, "package.json"), `{"dependencies":{"local-dev":"file:local-pkg","remote":"1.0.0"}}`, 0o644)
	if !hasLocalFileDependency(dir) {
		t.Fatal("file dependency should be detected")
	}
	writeTestFile(t, filepath.Join(dir, "package.json"), `{"dependencies":{"left-pad":"1.3.0"}}`, 0o644)
	if hasLocalFileDependency(dir) {
		t.Fatal("registry dependency should not count as local file dependency")
	}
	if err := prepareSourceRuntimeDependencies(context.Background(), dir, true); err != nil {
		t.Fatal(err)
	}
	if err := prepareSourceRuntimeDependencies(context.Background(), filepath.Join(t.TempDir(), "missing"), true); err != nil {
		t.Fatal(err)
	}

	reinstall := t.TempDir()
	writeTestFile(t, filepath.Join(reinstall, "package.json"), `{"dependencies":{"local":"file:missing-local"}}`, 0o644)
	if err := os.MkdirAll(filepath.Join(reinstall, "node_modules", "local"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := prepareRuntime(context.Background(), reinstall, true, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(reinstall, "node_modules")); !os.IsNotExist(err) {
		t.Fatalf("reinstall did not remove node_modules: %v", err)
	}

	noPackageJSON := t.TempDir()
	if runtimeDependenciesInstalled(noPackageJSON) {
		t.Fatal("missing package.json should not count as installed dependencies")
	}
	if packageLocalFileDependenciesAvailable(noPackageJSON) {
		t.Fatal("missing package.json should not report local file dependencies")
	}
}

func TestNPMInstallSelectsCIAndOfflineArgs(t *testing.T) {
	binDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "npm-args.log")
	writeTestFile(t, filepath.Join(binDir, "npm"), "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$NPM_ARGS_LOG\"\n", 0o755)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("NPM_ARGS_LOG", logPath)

	lockDir := t.TempDir()
	writeTestFile(t, filepath.Join(lockDir, "package-lock.json"), `{}`, 0o644)
	if err := npmInstall(context.Background(), lockDir, true, true); err != nil {
		t.Fatal(err)
	}
	shrinkwrapDir := t.TempDir()
	writeTestFile(t, filepath.Join(shrinkwrapDir, "npm-shrinkwrap.json"), `{}`, 0o644)
	if err := npmInstall(context.Background(), shrinkwrapDir, false, false); err != nil {
		t.Fatal(err)
	}

	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 {
		t.Fatalf("npm invocations=%q", raw)
	}
	if lines[0] != "ci --omit=dev --offline" {
		t.Fatalf("lockfile args=%q", lines[0])
	}
	if lines[1] != "ci" {
		t.Fatalf("shrinkwrap args=%q", lines[1])
	}
}

func TestNpmPackOutputAndErrorBranches(t *testing.T) {
	binDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "npm-mode.log")
	writeTestFile(t, filepath.Join(binDir, "npm"), `#!/bin/sh
case "$NPM_FAKE_MODE" in
empty) exit 0 ;;
fail) printf 'boom\n' >&2; exit 7 ;;
invalid) printf 'not json\n' ;;
missing) printf '[{}]\n' ;;
*) printf 'npm notice filename: misleading.tgz\n' >&2; printf '[{"filename":"pkg-1.0.0.tgz"}]\n' ;;
esac
`, 0o755)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("NPM_FAKE_LOG", logPath)

	t.Setenv("NPM_FAKE_MODE", "ok")
	packed, err := npmPack(context.Background(), t.TempDir(), filepath.Join(t.TempDir(), "packed"))
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(packed) != "pkg-1.0.0.tgz" {
		t.Fatalf("packed path=%q", packed)
	}

	t.Setenv("NPM_FAKE_MODE", "empty")
	if _, err := npmPack(context.Background(), t.TempDir(), filepath.Join(t.TempDir(), "packed")); err == nil || !strings.Contains(err.Error(), "did not produce") {
		t.Fatalf("expected empty npm pack output error, got %v", err)
	}

	t.Setenv("NPM_FAKE_MODE", "invalid")
	if _, err := npmPack(context.Background(), t.TempDir(), filepath.Join(t.TempDir(), "packed")); err == nil || !strings.Contains(err.Error(), "parse npm pack JSON output") {
		t.Fatalf("expected invalid npm pack JSON error, got %v", err)
	}

	t.Setenv("NPM_FAKE_MODE", "missing")
	if _, err := npmPack(context.Background(), t.TempDir(), filepath.Join(t.TempDir(), "packed")); err == nil || !strings.Contains(err.Error(), "did not produce") {
		t.Fatalf("expected missing npm pack filename error, got %v", err)
	}

	t.Setenv("NPM_FAKE_MODE", "fail")
	if _, err := runNPMOutput(context.Background(), t.TempDir(), []string{"pack"}); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("expected npm failure output, got %v", err)
	}
}

func TestPackageJSONAndPathHelpers(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "package.json"), `{"name":"echo-wrapper","bin":"bin/echo.js","scripts":{"build":"tsc"}}`, 0o644)
	if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(dir, "bin/echo.js"), "console.log('ok')", 0o644)
	entry, err := inferPackageBin(dir)
	if err != nil {
		t.Fatal(err)
	}
	if entry != filepath.Clean("bin/echo.js") {
		t.Fatalf("entry=%q", entry)
	}
	scripts, err := readPackageScripts(dir)
	if err != nil {
		t.Fatal(err)
	}
	if scripts["build"] != "tsc" {
		t.Fatalf("scripts=%+v", scripts)
	}
	if err := validatePackageFile(dir, "bin", "package.json bin"); err == nil || !strings.Contains(err.Error(), "regular file") {
		t.Fatalf("expected regular file error, got %v", err)
	}

	writeTestFile(t, filepath.Join(dir, "package.json"), `{"name":"echo-wrapper","bin":{"echo-wrapper":42}}`, 0o644)
	if _, err := parsePackageBin(dir); err == nil || !strings.Contains(err.Error(), "target must be a string") {
		t.Fatalf("expected non-string bin target error, got %v", err)
	}
	writeTestFile(t, filepath.Join(dir, "package.json"), `{"name":"echo-wrapper","bin":{"echo-wrapper":"bin/echo.js"}}`, 0o644)
	if entry, err := parsePackageBin(dir); err != nil || entry != filepath.Clean("bin/echo.js") {
		t.Fatalf("expected single map bin target, entry=%q err=%v", entry, err)
	}
	writeTestFile(t, filepath.Join(dir, "package.json"), `{"name":"echo-wrapper","bin":{}}`, 0o644)
	if _, err := parsePackageBinTargets(dir); err == nil || !strings.Contains(err.Error(), "bin is required") {
		t.Fatalf("expected empty bin target error, got %v", err)
	}
	writeTestFile(t, filepath.Join(dir, "package.json"), `{"name":"echo-wrapper","bin":{"echo-wrapper":42}}`, 0o644)
	if _, err := parsePackageBinTargets(dir); err == nil || !strings.Contains(err.Error(), "target must be a string") {
		t.Fatalf("expected non-string bin target list error, got %v", err)
	}
	writeTestFile(t, filepath.Join(dir, "package.json"), `{"name":"echo-wrapper","bin":"/bin/echo.js"}`, 0o644)
	if _, err := parsePackageBinTargets(dir); err == nil || !strings.Contains(err.Error(), "relative") {
		t.Fatalf("expected invalid bin target list error, got %v", err)
	}
	writeTestFile(t, filepath.Join(dir, "package.json"), `{`, 0o644)
	if _, err := parsePackageBin(dir); err == nil {
		t.Fatal("expected invalid package.json error")
	}
	if _, err := parsePackageBinTargets(dir); err == nil {
		t.Fatal("expected invalid package.json target list error")
	}
	missing := filepath.Join(t.TempDir(), "missing")
	if _, err := readPackageScripts(missing); err == nil {
		t.Fatal("expected package.json read error")
	}
	if _, err := parsePackageBinTargets(missing); err == nil || !strings.Contains(err.Error(), "package.json cannot be read") {
		t.Fatalf("expected package bin targets read error, got %v", err)
	}
	if _, err := inferPackageBin(missing); err == nil || !strings.Contains(err.Error(), "package.json cannot be read") {
		t.Fatalf("expected infer package bin read error, got %v", err)
	}

	outside := t.TempDir()
	writeTestFile(t, filepath.Join(outside, "entry.js"), "console.log('outside')", 0o644)
	if err := validatePackageFile(dir, filepath.Join("..", filepath.Base(outside), "entry.js"), "package.json bin"); err == nil {
		t.Fatal("expected path outside package error")
	}
	if err := validatePackageFile(dir, "missing.js", "package.json bin"); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("expected missing package file error, got %v", err)
	}
}

func TestPackageBinServiceNameBranches(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(dir, "bin/echo.js"), "console.log('echo')", 0o644)

	writeTestFile(t, filepath.Join(dir, "package.json"), `{"bin":{"echo":"bin/echo.js","other":"bin/missing.js"}}`, 0o644)
	entry, err := parsePackageBinForService(dir, "echo")
	if err != nil {
		t.Fatal(err)
	}
	if entry != filepath.Clean("bin/echo.js") {
		t.Fatalf("entry=%q", entry)
	}
	if entry, err := inferPackageBinForService(dir, "echo"); err != nil || entry != filepath.Clean("bin/echo.js") {
		t.Fatalf("infer entry=%q err=%v", entry, err)
	}
	if !packageBinTargetsExist(dir, []string{"bin/echo.js"}) {
		t.Fatal("existing bin target was not detected")
	}
	if packageBinTargetsExist(dir, []string{"bin/missing.js"}) {
		t.Fatal("missing bin target was reported as existing")
	}

	if _, err := parsePackageBinForService(dir, "missing"); err == nil || !strings.Contains(err.Error(), "missing entry") {
		t.Fatalf("expected missing service bin error, got %v", err)
	}
	writeTestFile(t, filepath.Join(dir, "package.json"), `{"bin":{"echo":42}}`, 0o644)
	if _, err := parsePackageBinForService(dir, "echo"); err == nil || !strings.Contains(err.Error(), "target must be a string") {
		t.Fatalf("expected non-string service bin error, got %v", err)
	}
	writeTestFile(t, filepath.Join(dir, "package.json"), `{"bin":{"echo":"/abs.js"}}`, 0o644)
	if _, err := parsePackageBinForService(dir, "echo"); err == nil || !strings.Contains(err.Error(), "relative") {
		t.Fatalf("expected invalid service bin path error, got %v", err)
	}
	writeTestFile(t, filepath.Join(dir, "package.json"), `{"bin":"bin/missing.js"}`, 0o644)
	if _, err := inferPackageBinForService(dir, ""); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("expected missing inferred bin file error, got %v", err)
	}
	writeTestFile(t, filepath.Join(dir, "package.json"), `{"bin":"/abs.js"}`, 0o644)
	if _, err := parsePackageBinForService(dir, ""); err == nil || !strings.Contains(err.Error(), "relative") {
		t.Fatalf("expected invalid string bin path error, got %v", err)
	}
}

func TestManifestAndSourceRootHelpers(t *testing.T) {
	dir := t.TempDir()
	if _, err := readManifest(dir); err == nil {
		t.Fatal("expected missing manifest error")
	}
	writeTestFile(t, filepath.Join(dir, "service.json"), `{"schema":42}`, 0o644)
	if _, err := readManifest(dir); err == nil {
		t.Fatal("expected manifest type error")
	}

	if got := recursiveBasePackageSource("not-git//svc", "fallback"); got != "fallback" {
		t.Fatalf("non-git recursive base=%q", got)
	}
	if got := recursiveBasePackageSource("https://%zz", "fallback"); got != "fallback" {
		t.Fatalf("invalid git recursive base=%q", got)
	}
	if got := recursiveBasePackageSource("https://host.example/repo.git//svc", "fallback"); got != "https://host.example/repo.git" {
		t.Fatalf("git recursive base without ref=%q", got)
	}
	if got := sourceWithServiceRootForPackage("https://host.example/repo.git", "svc"); got != "https://host.example/repo.git//svc" {
		t.Fatalf("git source with root without ref=%q", got)
	}
}

func TestRepoRootAndNormalizePackageDirHelpers(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "go.mod"), "module fixture\n", 0o644)
	if err := os.MkdirAll(filepath.Join(root, "sdk"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(root, "sdk/package.json"), `{"name":"sdk"}`, 0o644)
	child := filepath.Join(root, "a", "b")
	if err := os.MkdirAll(child, 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := findRepoRootFrom(child)
	if err != nil {
		t.Fatal(err)
	}
	if got != root {
		t.Fatalf("repo root=%q want %q", got, root)
	}
	if _, err := findRepoRootFrom(t.TempDir()); err == nil {
		t.Fatal("expected missing repo root error")
	}

	pkg := filepath.Join(t.TempDir(), "package")
	nested := filepath.Join(pkg, "echo-wrapper")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := normalizePackageDir(pkg); got != nested {
		t.Fatalf("single child normalized to %q want %q", got, nested)
	}
	writeTestFile(t, filepath.Join(pkg, "service.json"), `{}`, 0o644)
	if got := normalizePackageDir(pkg); got != pkg {
		t.Fatalf("service root normalized to %q want %q", got, pkg)
	}

	multi := t.TempDir()
	if err := os.Mkdir(filepath.Join(multi, "one"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(multi, "two"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := normalizePackageDir(multi); got != multi {
		t.Fatalf("multi child normalized to %q want %q", got, multi)
	}
}

func TestReplaceServiceDirRollbackAndCleanup(t *testing.T) {
	parent := t.TempDir()
	serviceDir := filepath.Join(parent, "svc")
	prepared := filepath.Join(parent, "prepared")
	if err := os.MkdirAll(prepared, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(prepared, "new.txt"), "new", 0o644)
	rollback, cleanup, err := replaceServiceDir(serviceDir, prepared)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(serviceDir, "new.txt")); err != nil {
		t.Fatalf("prepared dir not moved into service dir: %v", err)
	}
	if err := rollback(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(serviceDir); !os.IsNotExist(err) {
		t.Fatalf("new service dir was not removed on rollback: %v", err)
	}
	if err := cleanup(); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(serviceDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(serviceDir, "old.txt"), "old", 0o644)
	prepared = filepath.Join(parent, "prepared2")
	if err := os.MkdirAll(prepared, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(prepared, "new.txt"), "new", 0o644)
	rollback, cleanup, err = replaceServiceDir(serviceDir, prepared)
	if err != nil {
		t.Fatal(err)
	}
	if err := rollback(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(serviceDir, "old.txt")); err != nil {
		t.Fatalf("old service dir was not restored: %v", err)
	}
	if err := cleanup(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := replaceServiceDir(filepath.Join(parent, "missing-prepared-target"), filepath.Join(parent, "missing-prepared")); err == nil {
		t.Fatal("expected missing prepared dir rename error")
	}
}

func TestCopyFileAndCopyDirHelpers(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.txt")
	writeTestFile(t, src, "hello", 0o640)
	dst := filepath.Join(dir, "nested", "dst.txt")
	if err := copyFile(src, dst, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "hello" {
		t.Fatalf("copied body=%q", got)
	}
	if info, err := os.Stat(dst); err != nil || info.Mode().Perm() != 0o600 {
		if err != nil {
			t.Fatal(err)
		}
		t.Fatalf("copied mode=%v", info.Mode().Perm())
	}
	if err := copyFile(filepath.Join(dir, "missing.txt"), filepath.Join(dir, "bad", "dst.txt"), 0o600); err == nil {
		t.Fatal("expected missing source error")
	}
	if err := copyFile(src, filepath.Join(dir, "nested"), 0o600); err == nil {
		t.Fatal("expected destination directory error")
	}
	if err := copyFile(treeReadErrorSource(t, dir), filepath.Join(dir, "read-error.txt"), 0o600); err == nil {
		t.Fatal("expected source read error")
	}

	tree := filepath.Join(dir, "tree")
	if err := os.MkdirAll(filepath.Join(tree, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(tree, "sub/file.txt"), "data", 0o644)
	if err := os.Symlink("sub/file.txt", filepath.Join(tree, "link.txt")); err != nil {
		t.Fatal(err)
	}
	copied := filepath.Join(dir, "copied")
	if err := copyDir(tree, copied); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(copied, "sub/file.txt")); err != nil {
		t.Fatalf("regular file not copied: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(copied, "link.txt")); !os.IsNotExist(err) {
		t.Fatalf("symlink should be skipped, err=%v", err)
	}
	if err := copyDir(filepath.Join(dir, "missing-tree"), filepath.Join(dir, "missing-copy")); err == nil {
		t.Fatal("expected missing tree copy error")
	}
}

func treeReadErrorSource(t *testing.T, dir string) string {
	t.Helper()
	sourceDir := filepath.Join(dir, "source-dir")
	if err := os.MkdirAll(sourceDir, 0o755); err != nil {
		t.Fatal(err)
	}
	return sourceDir
}

func TestTarGzUntarAndUnzipHelpers(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	if err := os.MkdirAll(filepath.Join(src, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(src, "sub", "file.txt"), "hello", 0o640)
	if err := os.Symlink("sub/file.txt", filepath.Join(src, "link.txt")); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(dir, "package.tgz")
	if err := tarGzDir(src, archive); err != nil {
		t.Fatal(err)
	}
	extracted := filepath.Join(dir, "extracted")
	if err := untarGz(archive, extracted); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(extracted, "package", "sub", "file.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "hello" {
		t.Fatalf("untar body=%q", got)
	}
	if _, err := os.Lstat(filepath.Join(extracted, "package", "link.txt")); !os.IsNotExist(err) {
		t.Fatalf("symlink should not be archived, err=%v", err)
	}

	zipPath := filepath.Join(dir, "package.zip")
	zipFile, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(zipFile)
	dirInfo, err := os.Stat(src)
	if err != nil {
		t.Fatal(err)
	}
	dirHeaderInfo, err := zip.FileInfoHeader(dirInfo)
	if err != nil {
		t.Fatal(err)
	}
	dirHeaderInfo.Name = "package/"
	dirHeader, err := zw.CreateHeader(dirHeaderInfo)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dirHeader.Write(nil); err != nil {
		t.Fatal(err)
	}
	fileHeader, err := zw.Create("package/bin.js")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fileHeader.Write([]byte("console.log('zip')")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zipFile.Close(); err != nil {
		t.Fatal(err)
	}
	unzipped := filepath.Join(dir, "unzipped")
	if err := unzip(zipPath, unzipped); err != nil {
		t.Fatal(err)
	}
	got, err = os.ReadFile(filepath.Join(unzipped, "package", "bin.js"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "console.log('zip')" {
		t.Fatalf("unzip body=%q", got)
	}

	unsafeTGZ := filepath.Join(dir, "unsafe.tgz")
	writeTarArchive(t, unsafeTGZ, tarEntry{name: "../escape.txt", body: "bad"})
	if err := untarGz(unsafeTGZ, filepath.Join(dir, "unsafe-out")); err == nil || !strings.Contains(err.Error(), "unsafe archive path") {
		t.Fatalf("expected unsafe tgz path error, got %v", err)
	}
	unsafeZip := filepath.Join(dir, "unsafe.zip")
	writeZipEntries(t, unsafeZip, zipEntry{name: "../escape.txt", body: "bad"})
	if err := unzip(unsafeZip, filepath.Join(dir, "unsafe-zip-out")); err == nil || !strings.Contains(err.Error(), "unsafe archive path") {
		t.Fatalf("expected unsafe zip path error, got %v", err)
	}
	if err := tarGzDir(filepath.Join(dir, "missing-src"), filepath.Join(dir, "missing-src.tgz")); err == nil {
		t.Fatal("expected missing source tar error")
	}
	if err := untarGz(filepath.Join(dir, "missing.tgz"), filepath.Join(dir, "missing-out")); err == nil {
		t.Fatal("expected missing tgz error")
	}
	invalidTar := filepath.Join(dir, "invalid-tar.tgz")
	var invalid bytes.Buffer
	invalidGz := gzip.NewWriter(&invalid)
	if _, err := invalidGz.Write([]byte("not tar")); err != nil {
		t.Fatal(err)
	}
	if err := invalidGz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(invalidTar, invalid.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := untarGz(invalidTar, filepath.Join(dir, "invalid-tar-out")); err == nil {
		t.Fatal("expected invalid tar error")
	}
	if err := unzip(filepath.Join(dir, "missing.zip"), filepath.Join(dir, "missing-zip-out")); err == nil {
		t.Fatal("expected missing zip error")
	}
}

func TestUnzipKeepsPermissionBitsWithoutUnixCreatorHost(t *testing.T) {
	dir := t.TempDir()
	const (
		fat    = 0 << 8
		os2    = 6 << 8
		ntfs   = 11 << 8
		unix   = 3 << 8
		macos  = 19 << 8
		dosDir = 0x10
		dosRO  = 0x01
	)
	unixAttrs := func(mode os.FileMode) uint32 { return uint32(mode) << 16 }
	zipPath := filepath.Join(dir, "package.zip")
	writeZipEntries(t, zipPath,
		zipEntry{name: "package/bin/", creator: fat, attrs: unixAttrs(0o755) | dosDir},
		zipEntry{name: "package/bin/entry.js", creator: fat, attrs: unixAttrs(0o755), body: "#!/bin/sh\n"},
		zipEntry{name: "package/service.json", creator: ntfs, attrs: unixAttrs(0o644), body: "{}"},
		zipEntry{name: "package/private.txt", creator: unix, attrs: unixAttrs(0o600), body: "private"},
		zipEntry{name: "package/docs/", creator: fat, attrs: dosDir},
		zipEntry{name: "package/docs/readme.txt", creator: fat, attrs: 0x20, body: "readme"},
		zipEntry{name: "package/docs/locked.txt", creator: fat, attrs: 0x21, body: "locked"},
		// Nothing the owner can read counts as nothing recorded.
		zipEntry{name: "package/bare.json", creator: unix, attrs: 0, body: "{}"},
		zipEntry{name: "package/junk.txt", creator: fat, attrs: unixAttrs(0o001), body: "junk"},
		zipEntry{name: "package/os2.txt", creator: os2, attrs: 0, body: "os2"},
		// The read-only attribute counts whatever the host, like the mode it replaces.
		zipEntry{name: "package/ro-unix.txt", creator: unix, attrs: dosRO, body: "ro"},
		zipEntry{name: "package/ro-macos.txt", creator: macos, attrs: dosRO, body: "ro"},
		zipEntry{name: "package/ro-os2.txt", creator: os2, attrs: dosRO, body: "ro"},
		zipEntry{name: "package/ro-ntfs.txt", creator: ntfs, attrs: dosRO, body: "ro"},
		// A directory gets the owner bits the import needs, and nothing beyond what was recorded.
		zipEntry{name: "package/lib/", creator: fat, attrs: unixAttrs(0o644) | dosDir},
		zipEntry{name: "package/lib/a.js", creator: fat, attrs: unixAttrs(0o644), body: "a"},
		zipEntry{name: "package/private-dir/", creator: unix, attrs: unixAttrs(0o500)},
		zipEntry{name: "package/private-dir/b.js", creator: unix, attrs: unixAttrs(0o600), body: "b"},
		zipEntry{name: "package/readonly/", creator: unix, attrs: unixAttrs(0o555)},
		zipEntry{name: "package/readonly/c.js", creator: unix, attrs: unixAttrs(0o644), body: "c"},
	)
	out := filepath.Join(dir, "out")
	if err := unzip(zipPath, out); err != nil {
		t.Fatal(err)
	}
	for _, check := range []struct {
		path string
		mask os.FileMode
		want os.FileMode
	}{
		{"package/bin/entry.js", 0o100, 0o100},
		{"package/bin", 0o500, 0o500},
		{"package/service.json", 0o111, 0},
		{"package/service.json", 0o200, 0o200},
		{"package/private.txt", 0o077, 0},
		{"package/docs", 0o500, 0o500},
		{"package/docs/readme.txt", 0o022, 0},
		{"package/docs/readme.txt", 0o600, 0o600},
		{"package/docs/locked.txt", 0o222, 0},
		{"package/docs/locked.txt", 0o400, 0o400},
		{"package/bare.json", 0o200, 0o200},
		{"package/bare.json", 0o111, 0},
		{"package/junk.txt", 0o111, 0},
		{"package/junk.txt", 0o600, 0o600},
		{"package/os2.txt", 0o400, 0o400},
		{"package/ro-unix.txt", 0o222, 0},
		{"package/ro-unix.txt", 0o400, 0o400},
		{"package/ro-macos.txt", 0o222, 0},
		{"package/ro-macos.txt", 0o400, 0o400},
		{"package/ro-os2.txt", 0o222, 0},
		{"package/ro-os2.txt", 0o400, 0o400},
		{"package/ro-ntfs.txt", 0o222, 0},
		{"package/ro-ntfs.txt", 0o400, 0o400},
		{"package/lib", 0o700, 0o700},
		{"package/lib", 0o055, 0o044},
		{"package/lib/a.js", 0o400, 0o400},
		{"package/private-dir", 0o500, 0o500},
		{"package/private-dir", 0o077, 0},
		{"package/private-dir/b.js", 0o077, 0},
		{"package/readonly", 0o500, 0o500},
		{"package/readonly", 0o200, 0o200},
		{"package/readonly/c.js", 0o400, 0o400},
	} {
		path := filepath.Join(out, filepath.FromSlash(check.path))
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm() & check.mask; got != check.want {
			t.Fatalf("%s: mode %04o, want %04o under mask %04o", check.path, info.Mode().Perm(), check.want, check.mask)
		}
		if !info.IsDir() {
			if _, err := os.ReadFile(path); err != nil {
				t.Fatalf("%s cannot be read back: %v", check.path, err)
			}
		}
	}
}

func TestPrepareSourceRejectsUnsupportedAndInvalidArchives(t *testing.T) {
	dataDir, s := openTestStore(t)
	imp := &Importer{DataDir: dataDir, Store: s}

	if _, err := imp.prepareSource(context.Background(), Options{Source: "ssh://github.com/acme/repo.git"}, t.TempDir()); err == nil || !strings.Contains(err.Error(), "only https:// Git remotes are supported") {
		t.Fatalf("expected unsupported git source parse error, got %v", err)
	}
	if _, err := imp.prepareSource(context.Background(), Options{Source: filepath.Join(t.TempDir(), "missing.tgz")}, t.TempDir()); err == nil {
		t.Fatal("expected missing source error")
	}

	badArchive := filepath.Join(t.TempDir(), "package.tgz")
	writeTestFile(t, badArchive, "not gzip", 0o644)
	if _, err := imp.prepareSource(context.Background(), Options{Source: badArchive}, t.TempDir()); err == nil {
		t.Fatal("expected invalid archive error")
	}

	uploadPath := filepath.Join(t.TempDir(), "upload.tgz")
	writeTestFile(t, uploadPath, "not gzip", 0o644)
	if _, err := imp.prepareSource(context.Background(), Options{
		Source: "/client/path",
		Upload: &UploadedSource{Kind: UploadKindDirectory, Path: uploadPath},
	}, t.TempDir()); err == nil || !strings.Contains(err.Error(), "client-upload") || strings.Contains(err.Error(), "/client/path") {
		t.Fatalf("expected sanitized uploaded source prefix error, got %v", err)
	}
	if _, err := imp.prepareSource(context.Background(), Options{
		Source: "client-upload:package.txt",
		Upload: &UploadedSource{Kind: UploadKindArchive, Path: uploadPath},
	}, t.TempDir()); err == nil || !strings.Contains(err.Error(), "must end with") {
		t.Fatalf("expected unsupported uploaded archive suffix error, got %v", err)
	}
	if _, err := imp.prepareSource(context.Background(), Options{
		Source: "client-upload:package",
		Upload: &UploadedSource{Kind: UploadKind("other"), Path: uploadPath},
	}, t.TempDir()); err == nil || !strings.Contains(err.Error(), "unsupported uploaded source kind") {
		t.Fatalf("expected unsupported uploaded source kind error, got %v", err)
	}
}

func TestReplaceLocalExampleSDKBranches(t *testing.T) {
	plain := t.TempDir()
	writeTestFile(t, filepath.Join(plain, "package.json"), `{"name":"plain"}`, 0o644)
	if err := replaceLocalExampleSDK(plain); err != nil {
		t.Fatal(err)
	}
	withSDK := t.TempDir()
	writeTestFile(t, filepath.Join(withSDK, "package.json"), `{"name":"plain","dependencies":{"@chaitin-ai/octobus-sdk":"*"}}`, 0o644)
	if err := replaceLocalExampleSDK(withSDK); err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "go.mod"), "module fixture\n", 0o644)
	if err := os.MkdirAll(filepath.Join(root, "sdk", "dist"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(root, "sdk/package.json"), `{"name":"@chaitin-ai/octobus-sdk"}`, 0o644)
	writeTestFile(t, filepath.Join(root, "sdk/dist/cli.js"), "console.log('local sdk')\n", 0o644)
	runtimeDir := filepath.Join(root, "examples", "streaming")
	if err := os.MkdirAll(filepath.Join(runtimeDir, "node_modules/@chaitin-ai/octobus-sdk"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(runtimeDir, "package.json"), `{"name":"octobus-calculator-js","dependencies":{"@chaitin-ai/octobus-sdk":"*"}}`, 0o644)
	writeTestFile(t, filepath.Join(runtimeDir, "node_modules/@chaitin-ai/octobus-sdk/old.txt"), "old", 0o644)
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Chdir(wd); err != nil {
			t.Fatalf("restore cwd: %v", err)
		}
	}()
	if err := os.Chdir(filepath.Join(root, "examples")); err != nil {
		t.Fatal(err)
	}
	if err := replaceLocalExampleSDK(runtimeDir); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(runtimeDir, "node_modules/@chaitin-ai/octobus-sdk/dist/cli.js"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "console.log('local sdk')\n" {
		t.Fatalf("local sdk was not copied: %s", got)
	}
	if _, err := os.Stat(filepath.Join(runtimeDir, "node_modules/@chaitin-ai/octobus-sdk/old.txt")); !os.IsNotExist(err) {
		t.Fatalf("old sdk directory was not replaced: %v", err)
	}

	missingDistRoot := t.TempDir()
	writeTestFile(t, filepath.Join(missingDistRoot, "go.mod"), "module fixture\n", 0o644)
	if err := os.MkdirAll(filepath.Join(missingDistRoot, "sdk"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(missingDistRoot, "sdk/package.json"), `{"name":"@chaitin-ai/octobus-sdk"}`, 0o644)
	missingDistRuntime := filepath.Join(missingDistRoot, "examples", "calculator")
	if err := os.MkdirAll(missingDistRuntime, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(missingDistRuntime, "package.json"), `{"name":"octobus-calculator-js","dependencies":{"@chaitin-ai/octobus-sdk":"*"}}`, 0o644)
	if err := os.Chdir(missingDistRoot); err != nil {
		t.Fatal(err)
	}
	err = replaceLocalExampleSDK(missingDistRuntime)
	if err == nil || !strings.Contains(err.Error(), "task sdk:build") || !strings.Contains(err.Error(), filepath.Join("sdk", "dist", "cli.js")) {
		t.Fatalf("expected actionable missing local sdk build error, got %v", err)
	}

	missingRoot := t.TempDir()
	writeTestFile(t, filepath.Join(missingRoot, "package.json"), `{"name":"octobus-calculator-js","dependencies":{"@chaitin-ai/octobus-sdk":"*"}}`, 0o644)
	if err := os.Chdir(missingRoot); err != nil {
		t.Fatal(err)
	}
	if err := replaceLocalExampleSDK(missingRoot); err == nil || !strings.Contains(err.Error(), "repo root") {
		t.Fatalf("expected missing repo root error, got %v", err)
	}
}

func openTestStore(t *testing.T) (string, *store.Store) {
	t.Helper()
	dataDir := filepath.Join(t.TempDir(), "data")
	s, err := store.Open(filepath.Join(dataDir, "octobus.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	})
	return dataDir, s
}

func writeTestPackage(t *testing.T, pkg, manifest string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(pkg, "proto"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(pkg, "node_modules"), 0o755); err != nil {
		t.Fatal(err)
	}
	// npm pack drops an empty node_modules, and a packed package with neither
	// node_modules nor declared dependencies installs at import time (npm
	// refreshes the lockfile), which makes it unshareable. Give the fixture a
	// carried entry so the packed form is shareable, matching multi-service
	// fixtures and real packed service packages.
	writeIgnoredServiceJSON(t, filepath.Join(pkg, "node_modules", "carried"))
	if err := os.MkdirAll(filepath.Join(pkg, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(pkg, "service.json"), manifest, 0o644)
	writeTestFile(t, filepath.Join(pkg, "package.json"), `{"name":"echo-wrapper","version":"1.0.0","bin":{"`+testManifestName(t, manifest)+`":"bin/echo.js"}}`, 0o644)
	writeTestFile(t, filepath.Join(pkg, "bin/echo.js"), "#!/bin/sh\n", 0o755)
	writeTestFile(t, filepath.Join(pkg, "config.schema.json"), `{"type":"object"}`, 0o644)
	writeTestFile(t, filepath.Join(pkg, "secret.schema.json"), `{"type":"object"}`, 0o644)
	writeTestFile(t, filepath.Join(pkg, "proto/echo.proto"), `syntax = "proto3";
package echo.v1;
service EchoService { rpc Echo(EchoRequest) returns (EchoResponse); }
message EchoRequest { string text = 1; }
message EchoResponse { string text = 1; }
`, 0o644)
	return pkg
}

type multiServiceTestPackage struct {
	Root     string
	Services []multiServiceTestService
}

type multiServiceTestService struct {
	ServiceRoot string
	ID          string
	NodeEntry   string
	MethodFull  string
}

func writeMultiServiceTestPackage(t *testing.T, root string) multiServiceTestPackage {
	t.Helper()
	services := []multiServiceTestService{
		{ServiceRoot: "vendor__alpha", ID: "alpha-service", NodeEntry: "bin/alpha-service.js", MethodFull: "alpha.v1.AlphaService/Call"},
		{ServiceRoot: "vendor__beta", ID: "beta-service", NodeEntry: "bin/beta-service.js", MethodFull: "beta.v1.BetaService/Call"},
		{ServiceRoot: "nested/vendor__gamma", ID: "gamma-service", NodeEntry: "bin/gamma-service.js", MethodFull: "gamma.v1.GammaService/Call"},
	}
	if err := os.MkdirAll(filepath.Join(root, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "node_modules"), 0o755); err != nil {
		t.Fatal(err)
	}
	bin := map[string]string{}
	files := []string{"bin", "vendor__alpha", "vendor__beta", "nested"}
	for _, service := range services {
		bin[service.ID] = service.NodeEntry
		writeTestFile(t, filepath.Join(root, filepath.FromSlash(service.NodeEntry)), "#!/bin/sh\n", 0o755)
		writeMultiServiceRoot(t, root, service)
	}
	pkg := map[string]any{
		"name":    "multi-service-fixture",
		"version": "1.0.0",
		"bin":     bin,
		"files":   files,
	}
	raw, err := json.Marshal(pkg)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(root, "package.json"), string(raw), 0o644)
	writeIgnoredServiceJSON(t, filepath.Join(root, "node_modules", "ignored"))
	writeIgnoredServiceJSON(t, filepath.Join(root, ".git", "ignored"))
	writeIgnoredServiceJSON(t, filepath.Join(root, ".hidden", "ignored"))
	if err := os.MkdirAll(filepath.Join(root, "plain-dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	return multiServiceTestPackage{Root: root, Services: services}
}

func writeMultiServiceRoot(t *testing.T, root string, service multiServiceTestService) {
	t.Helper()
	serviceDir := filepath.Join(root, filepath.FromSlash(service.ServiceRoot))
	if err := os.MkdirAll(serviceDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(serviceDir, "proto"), 0o755); err != nil {
		t.Fatal(err)
	}
	methodService, _, ok := strings.Cut(service.MethodFull, "/")
	if !ok {
		t.Fatalf("invalid method full name %q", service.MethodFull)
	}
	lastDot := strings.LastIndex(methodService, ".")
	if lastDot < 0 {
		t.Fatalf("invalid method full name %q", service.MethodFull)
	}
	protoPackage := methodService[:lastDot]
	serviceName := methodService[lastDot+1:]
	manifest := map[string]any{
		"schema":       "chaitin.octobus.service.v1",
		"name":         service.ID,
		"displayName":  service.ID + " display",
		"configSchema": "config.schema.json",
		"secretSchema": "secret.schema.json",
		"proto": map[string]any{
			"roots": []string{"proto"},
			"files": []string{"proto/service.proto"},
		},
	}
	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(serviceDir, "service.json"), string(raw), 0o644)
	writeTestFile(t, filepath.Join(serviceDir, "config.schema.json"), `{"type":"object"}`, 0o644)
	writeTestFile(t, filepath.Join(serviceDir, "secret.schema.json"), `{"type":"object"}`, 0o644)
	writeTestFile(t, filepath.Join(serviceDir, "proto/service.proto"), `syntax = "proto3";
package `+protoPackage+`;
service `+serviceName+` { rpc Call(CallRequest) returns (CallResponse); }
message CallRequest { string text = 1; }
message CallResponse { string text = 1; }
`, 0o644)
}

func writeIgnoredServiceJSON(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(dir, "service.json"), `{"schema":"chaitin.octobus.service.v1","name":"ignored","proto":{"roots":["proto"],"files":["proto/ignored.proto"]}}`, 0o644)
}

func updateMultiServiceManifestName(t *testing.T, root, serviceRoot, name string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(serviceRoot), "service.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var manifest map[string]any
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatal(err)
	}
	manifest["name"] = name
	manifest["displayName"] = name + " display"
	updated, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, path, string(updated), 0o644)
}

func updatePackageBin(t *testing.T, root string, mutate func(map[string]string)) {
	t.Helper()
	path := filepath.Join(root, "package.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var pkg struct {
		Name    string            `json:"name"`
		Version string            `json:"version"`
		Bin     map[string]string `json:"bin"`
		Files   []string          `json:"files"`
	}
	if err := json.Unmarshal(raw, &pkg); err != nil {
		t.Fatal(err)
	}
	mutate(pkg.Bin)
	updated, err := json.Marshal(pkg)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, path, string(updated), 0o644)
}

func updatePackageFiles(t *testing.T, root string, mutate func([]string) []string) {
	t.Helper()
	path := filepath.Join(root, "package.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var pkg struct {
		Name    string            `json:"name"`
		Version string            `json:"version"`
		Bin     map[string]string `json:"bin"`
		Files   []string          `json:"files"`
	}
	if err := json.Unmarshal(raw, &pkg); err != nil {
		t.Fatal(err)
	}
	pkg.Files = mutate(pkg.Files)
	updated, err := json.Marshal(pkg)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, path, string(updated), 0o644)
}

func testManifestName(t *testing.T, manifest string) string {
	t.Helper()
	var m struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal([]byte(manifest), &m); err != nil || m.Name == "" {
		return "echo-wrapper"
	}
	return m.Name
}

func writeTestFile(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

func writeTarGzPackage(t *testing.T, dst, src string) {
	t.Helper()
	out, err := os.Create(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	gz := gzip.NewWriter(out)
	defer gz.Close()
	tw := tar.NewWriter(gz)
	defer tw.Close()
	walkPackage(t, src, func(path, rel string, info os.FileInfo) {
		hdr, err := tar.FileInfoHeader(info, "")
		if err != nil {
			t.Fatal(err)
		}
		hdr.Name = filepath.ToSlash(filepath.Join("package", rel))
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if info.IsDir() {
			return
		}
		in, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer in.Close()
		if _, err := io.Copy(tw, in); err != nil {
			t.Fatal(err)
		}
	})
}

func writeZipPackage(t *testing.T, dst, src string) {
	t.Helper()
	writeZipPackageWithCreatorHost(t, dst, src, 3)
}

// writeZipPackageWithCreatorHost is writeZipPackage with every entry's creator
// host forced to creatorHost (the high byte of "version made by"; 3 is Unix).
func writeZipPackageWithCreatorHost(t *testing.T, dst, src string, creatorHost uint16) {
	t.Helper()
	out, err := os.Create(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	zw := zip.NewWriter(out)
	defer zw.Close()
	walkPackage(t, src, func(path, rel string, info os.FileInfo) {
		name := filepath.ToSlash(filepath.Join("package", rel))
		if info.IsDir() {
			name += "/"
		}
		header, err := zip.FileInfoHeader(info)
		if err != nil {
			t.Fatal(err)
		}
		header.Name = name
		header.CreatorVersion = header.CreatorVersion&0xff | creatorHost<<8
		w, err := zw.CreateHeader(header)
		if err != nil {
			t.Fatal(err)
		}
		if info.IsDir() {
			return
		}
		in, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer in.Close()
		if _, err := io.Copy(w, in); err != nil {
			t.Fatal(err)
		}
	})
}

type tarEntry struct {
	name string
	body string
}

func writeTarArchive(t *testing.T, dst string, entries ...tarEntry) {
	t.Helper()
	out, err := os.Create(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	gz := gzip.NewWriter(out)
	defer gz.Close()
	tw := tar.NewWriter(gz)
	defer tw.Close()
	for _, entry := range entries {
		hdr := &tar.Header{Name: entry.name, Mode: 0o644, Size: int64(len(entry.body)), Typeflag: tar.TypeReg}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(entry.body)); err != nil {
			t.Fatal(err)
		}
	}
}

type zipEntry struct {
	name    string
	body    string
	creator uint16 // "version made by"; the high byte is the creator host
	attrs   uint32 // external file attributes
}

func writeZipEntries(t *testing.T, dst string, entries ...zipEntry) {
	t.Helper()
	out, err := os.Create(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	zw := zip.NewWriter(out)
	defer zw.Close()
	for _, entry := range entries {
		header := &zip.FileHeader{Name: entry.name, Method: zip.Store, CreatorVersion: entry.creator, ExternalAttrs: entry.attrs}
		w, err := zw.CreateHeader(header)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(entry.body)); err != nil {
			t.Fatal(err)
		}
	}
}

func walkPackage(t *testing.T, src string, fn func(path, rel string, info os.FileInfo)) {
	t.Helper()
	if err := filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if path == src {
			return nil
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		fn(path, rel, info)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func hasImportProgressStage(events []ImportProgressEvent, stage string) bool {
	for _, event := range events {
		if event.Stage == stage {
			return true
		}
	}
	return false
}

// The lock key must not depend on how the caller spells the data dir or on
// whether it exists yet. importLockKey resolves the longest existing ancestor
// and appends the missing tail, so `link/data` with `link -> real` and `data`
// not yet created keys the same as the already-created `real/data` -- keying
// the unresolved string instead would let two Importer values for the same
// logical dir take different locks and run concurrently, exactly the staging
// and commit corruption the lock exists to prevent. macOS /tmp symlinks to
// /private/tmp, so the pair below really does resolve differently.
func TestImportLockKeyStableAcrossDataDirCreation(t *testing.T) {
	base := t.TempDir()
	unresolved := filepath.Join(base, "link", "data")
	if err := os.Symlink(base, filepath.Join(base, "link")); err != nil {
		if errors.Is(err, syscall.EPERM) {
			t.Skip("symlink creation not permitted")
		}
		t.Fatal(err)
	}
	resolvedLink, err := filepath.EvalSymlinks(filepath.Join(base, "link"))
	if err != nil {
		t.Fatal(err)
	}

	// Lock A is taken while the data dir does not exist yet: its key resolves
	// through the link and appends the missing tail. Lock B is taken after the
	// dir exists, spelled through the resolved parent. Both must land on the
	// same lock.
	acquired := make(chan chan struct{}, 1)
	go func() {
		lock := importLock(unresolved)
		lock <- struct{}{}
		acquired <- lock
	}()
	lockA := <-acquired

	created := filepath.Join(resolvedLink, "data")
	if err := os.MkdirAll(created, 0o755); err != nil {
		t.Fatal(err)
	}
	lockB := importLock(created)
	select {
	case lockB <- struct{}{}:
		close(lockA)
		t.Fatal("lock B was free while lock A was still held: the two keyed differently")
	default:
	}
	<-lockB // not held; receive to leave no token behind
	close(lockA)
}
