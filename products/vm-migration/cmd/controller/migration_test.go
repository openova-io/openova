package main

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/go-logr/logr/funcr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/openova-io/openova/products/vm-migration/internal/controller/migration"
	landingmodule "github.com/openova-io/openova/products/vm-migration/internal/landing"
)

// imageLanding is LANDING_JSON with landing on and an image from its catalogue.
const imageLanding = `{"enabled":true,"moduleSource":"git::https://git.example.test/landing.git?ref=v1",` +
	`"varFiles":[{"source":"Inline","format":"HCL","inline":"x = 1"}],"volumeMode":"Filesystem",` +
	`"maxDisksPerWorker":3,"securityGroupIds":["sg-1","sg-2"],"rehearsalSubnetId":"subnet-9",` +
	`"rehearsalCidr":"10.9.0.0/24","applyTimeoutSeconds":600,"image":"ubuntu-22",` +
	`"machineImages":{"ubuntu-22":{"refs":{"native":"img-1"},"os_family":"linux","os_version":"22.04",` +
	`"arch":"x86_64","default_user":"ubuntu"}}}`

func ubuntu() map[string]landingmodule.MachineImage {
	return map[string]landingmodule.MachineImage{"ubuntu-22": {
		Refs: map[string]string{"native": "img-1"}, OSFamily: "linux", OSVersion: "22.04", Arch: "x86_64", DefaultUser: "ubuntu",
	}}
}

func TestLoadConfigReadsTheLandingImageAndItsCatalogue(t *testing.T) {
	env := fullEnv()
	env["LANDING_JSON"] = imageLanding
	cfg, err := loadConfig(getenv(env))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Landing.Image != "ubuntu-22" {
		t.Errorf("landing image = %q, want ubuntu-22", cfg.Landing.Image)
	}
	if !reflect.DeepEqual(cfg.Landing.MachineImages, ubuntu()) {
		t.Errorf("machine images = %+v, want %+v", cfg.Landing.MachineImages, ubuntu())
	}
}

func TestLandingRulesOnTheImage(t *testing.T) {
	cases := []struct {
		name    string
		landing landing
		want    string
	}{
		{"an image outside the catalogue", landing{VolumeMode: "Block", Image: "debian-12", MachineImages: ubuntu()},
			`landing.image "debian-12" is not a key of landing.machineImages`},
		{"an image with no catalogue", landing{VolumeMode: "Block", Image: "ubuntu-22"},
			`landing.image "ubuntu-22" is not a key of landing.machineImages`},
		{"an image of the catalogue", landing{VolumeMode: "Block", Image: "ubuntu-22", MachineImages: ubuntu()}, ""},
		{"no image with a catalogue", landing{VolumeMode: "Block", MachineImages: ubuntu()}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.landing.validate()
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("refused: %v", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("error = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

// TestMigrationConfigTakesTheLandingValues gives every field a value of its
// own, so a field left out of the wiring fails.
func TestMigrationConfigTakesTheLandingValues(t *testing.T) {
	env := fullEnv()
	env["LANDING_JSON"] = imageLanding
	cfg, err := loadConfig(getenv(env))
	if err != nil {
		t.Fatal(err)
	}
	want := migration.Config{
		Namespace:           "vm-migration-system",
		WorkerImage:         testWorker,
		WorkerPool:          "migration",
		ModuleSource:        "git::https://git.example.test/landing.git?ref=v1",
		VarFiles:            []json.RawMessage{json.RawMessage(`{"source":"Inline","format":"HCL","inline":"x = 1"}`)},
		VolumeMode:          corev1.PersistentVolumeFilesystem,
		MaxDisksPerWorker:   3,
		SecurityGroupIDs:    []string{"sg-1", "sg-2"},
		RehearsalSubnetID:   "subnet-9",
		ApplyTimeoutSeconds: 600,
		Image:               "ubuntu-22",
		MachineImages:       ubuntu(),
	}
	if got := migrationConfig(cfg); !reflect.DeepEqual(got, want) {
		t.Fatalf("migration config =\n%+v\nwant\n%+v", got, want)
	}
}

func unstartedManager(t *testing.T, logged *[]string) ctrl.Manager {
	t.Helper()
	scheme, err := newScheme()
	if err != nil {
		t.Fatal(err)
	}
	skip := true
	informers := &lockedInformers{FakeInformers: &informertest.FakeInformers{Scheme: scheme}}
	mgr, err := ctrl.NewManager(&rest.Config{Host: "http://127.0.0.1:1"}, ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		Controller:             ctrlconfig.Controller{SkipNameValidation: &skip},
		Logger:                 funcr.New(func(_, args string) { *logged = append(*logged, args) }, funcr.Options{}),
		NewCache: func(*rest.Config, cache.Options) (cache.Cache, error) {
			return informers, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return mgr
}

// TestRegisterReconcilersAddsTheMigrationControllerWhateverTheLandingSwitch:
// what landed must always be possible to roll back, so the Migration
// controller joins with landing off too, in the mode that lands nothing new;
// landing on without an image is refused before any reconciler joins, as the
// landing module does nothing with an empty image.
func TestRegisterReconcilersAddsTheMigrationControllerWhateverTheLandingSwitch(t *testing.T) {
	env := fullEnv()
	env["LANDING_JSON"] = strings.Replace(imageLanding, `"image":"ubuntu-22"`, `"image":""`, 1)
	if cfg, err := loadConfig(getenv(env)); err == nil || !strings.Contains(err.Error(), "landing.image is empty while landing.enabled is true") {
		t.Errorf("landing on without an image: loadConfig = %+v, %v; want the refusal naming landing.image", cfg.Landing, err)
	}
	off := strings.Replace(imageLanding, `"enabled":true`, `"enabled":false`, 1)
	bare := strings.Replace(strings.Replace(off, `"image":"ubuntu-22"`, `"image":""`, 1),
		`"moduleSource":"git::https://git.example.test/landing.git?ref=v1"`, `"moduleSource":""`, 1)
	if bare == off || !strings.Contains(bare, `"moduleSource":""`) {
		t.Fatalf("the landing values did not change: %s", bare)
	}
	cases := []struct {
		name    string
		landing string
		off     bool
	}{
		{"landing on with an image", imageLanding, false},
		{"landing off with an image", off, true},
		{"landing off with no image and no module source", bare, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var logged []string
			rec := &recordingManager{Manager: unstartedManager(t, &logged)}
			env := fullEnv()
			env["LANDING_JSON"] = tc.landing
			cfg, err := loadConfig(getenv(env))
			if err != nil {
				t.Fatal(err)
			}
			if err := registerReconcilers(rec, cfg, discoveryOf(allResources...), quiet()); err != nil {
				t.Fatal(err)
			}
			var controllers []controller.Controller
			for _, r := range rec.added {
				if c, ok := r.(controller.Controller); ok {
					controllers = append(controllers, c)
				}
			}
			if len(controllers) != 6 {
				t.Fatalf("%d controllers added, want 6", len(controllers))
			}
			if got := migrationConfig(cfg).LandingOff; got != tc.off {
				t.Fatalf("the Migration controller's LandingOff is %t, want %t", got, tc.off)
			}
			logged = nil
			controllers[5].GetLogger().Info("probe")
			if len(logged) != 1 || !strings.Contains(logged[0], `"controller"="migration"`) ||
				!strings.Contains(logged[0], `"controllerKind"="Migration"`) {
				t.Fatalf("the fifth controller logs %q, want the migration controller of Migration", logged)
			}
		})
	}
}

func TestRegisterReconcilersRefusesAMigrationConfiguration(t *testing.T) {
	var logged []string
	rec := &recordingManager{Manager: unstartedManager(t, &logged)}
	env := fullEnv()
	env["LANDING_JSON"] = imageLanding
	cfg, err := loadConfig(getenv(env))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Landing.ModuleSource = " "
	err = registerReconcilers(rec, cfg, discoveryOf(allResources...), quiet())
	if err == nil || !strings.HasPrefix(err.Error(), "migration reconciler: ") ||
		!strings.Contains(err.Error(), "the landing module source is empty") {
		t.Fatalf("error = %v, want the migration reconciler's refusal", err)
	}
}

// TestMigrationReconcilerReadsThroughTheAPIReader: a cached Job, pod, claim or
// Workspace can lag the API server; the reconciler reads them as it has them.
func TestMigrationReconcilerReadsThroughTheAPIReader(t *testing.T) {
	var logged []string
	mgr := unstartedManager(t, &logged)
	env := fullEnv()
	env["LANDING_JSON"] = imageLanding
	cfg, err := loadConfig(getenv(env))
	if err != nil {
		t.Fatal(err)
	}
	r := migrationReconciler(mgr, cfg)
	if r.Client != mgr.GetClient() {
		t.Error("the migration reconciler does not write through the manager's client")
	}
	if r.Reader != mgr.GetAPIReader() {
		t.Error("the migration reconciler does not read through the manager's API reader")
	}
	if r.Recorder == nil {
		t.Error("the migration reconciler has no event recorder")
	}
	if r.Now != nil {
		t.Error("the migration reconciler runs on a clock other than the wall clock")
	}
	if !reflect.DeepEqual(r.Config, migrationConfig(cfg)) {
		t.Errorf("config = %+v, want %+v", r.Config, migrationConfig(cfg))
	}
}
