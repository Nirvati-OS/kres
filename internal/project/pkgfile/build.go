// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Package pkgfile provides building blocks for Pkgfile.
package pkgfile

import (
	"fmt"
	"slices"
	"strings"

	"github.com/siderolabs/kres/internal/config"
	"github.com/siderolabs/kres/internal/dag"
	"github.com/siderolabs/kres/internal/output/dockerignore"
	"github.com/siderolabs/kres/internal/output/ghworkflow"
	"github.com/siderolabs/kres/internal/output/makefile"
	"github.com/siderolabs/kres/internal/output/renovate"
	"github.com/siderolabs/kres/internal/project/meta"
)

const (
	renovateMatchStringPkgfile = `# renovate: datasource=(?<datasource>.*?)(?:\s+extractVersion=(?<extractVersion>.+?))?(?:\s+versioning=(?<versioning>.+?))?\s+depName=(?<depName>.+?)?\s(?:.*_(?:version|VERSION):\s+(?<currentValue>.*))?(?:(\s)?.*_(?:ref|REF):\s+(?<currentDigest>.*))?` //nolint:lll
	customTypeRegex            = "regex"
)

// Build provides common pkgfile build environment settings.
type Build struct {
	meta              *meta.Options
	AdditionalTargets map[string][]string `yaml:"additionalTargets"`
	dag.BaseNode
	ReproducibleTargetName string   `yaml:"reproducibleTargetName"`
	BldrImageVersion       string   `yaml:"bldrImageVersion"`
	Targets                []string `yaml:"targets"`
	ExtraBuildArgs         []string `yaml:"extraBuildArgs"`
	Makefile               struct {
		ExtraVariables []struct {
			Name         string `yaml:"name"`
			DefaultValue string `yaml:"defaultValue"`
		} `yaml:"extraVariables"`
	} `yaml:"makefile"`
	UseBldrPkgTagResolver bool `yaml:"useBldrPkgTagResolver"`
	DisableCrossBuilder   bool `yaml:"disableCrossBuilder"`

	// Registry overrides the default "ghcr.io" push/pull registry. When set to
	// anything other than "ghcr.io", RegistryUsername/RegistryPassword (GitHub
	// Actions expressions, e.g. "${{ secrets.FOO }}") must also be set, since
	// only ghcr.io can be authenticated via the automatic GITHUB_TOKEN.
	Registry         string `yaml:"registry"`
	RegistryUsername string `yaml:"registryUsername"`
	RegistryPassword string `yaml:"registryPassword"`
}

// registryOrDefault returns the configured Registry, or "ghcr.io" if unset.
func (pkgfile *Build) registryOrDefault() string {
	if pkgfile.Registry == "" {
		return "ghcr.io"
	}

	return pkgfile.Registry
}

// loginStep returns a "Login to registry" step for the configured registry,
// using explicit credentials if set, otherwise the ghcr.io/GITHUB_TOKEN default.
func (pkgfile *Build) loginStep() *ghworkflow.JobStep {
	step := ghworkflow.Step("Login to registry").
		SetUsesWithComment(
			"docker/login-action@"+config.LoginActionRef,
			"version: "+config.LoginActionVersion,
		).
		SetWith("registry", pkgfile.registryOrDefault())

	if pkgfile.RegistryUsername != "" {
		step.SetWith("username", pkgfile.RegistryUsername).
			SetWith("password", pkgfile.RegistryPassword)
	} else {
		step.SetWith("username", "${{ github.repository_owner }}").
			SetWith("password", "${{ secrets.GITHUB_TOKEN }}")
	}

	return step
}

var (
	reproducibilityTestScript = `
@rm -rf $(ARTIFACTS)/build-a $(ARTIFACTS)/build-b
@$(MAKE) local-$* DEST=$(ARTIFACTS)/build-a
@$(MAKE) local-$* DEST=$(ARTIFACTS)/build-b TARGET_ARGS="--no-cache"
@touch -ch -t $$(date -d @$(SOURCE_DATE_EPOCH) +%Y%m%d0000) $(ARTIFACTS)/build-a $(ARTIFACTS)/build-b
@diffoscope $(ARTIFACTS)/build-a $(ARTIFACTS)/build-b
@rm -rf $(ARTIFACTS)/build-a $(ARTIFACTS)/build-b
`

	bldrDownloadScript = `
@curl -sSL https://github.com/siderolabs/bldr/releases/download/$(BLDR_RELEASE)/bldr-$(OPERATING_SYSTEM)-$(GOARCH) -o $(ARTIFACTS)/bldr
@chmod +x $(ARTIFACTS)/bldr
`
)

// NewBuild initializes Build.
func NewBuild(meta *meta.Options) *Build {
	return &Build{
		meta: meta,

		BldrImageVersion: config.BldrImageVersion,

		BaseNode: dag.NewBaseNode("pkgfile"),
	}
}

// CompileDockerignore implements dockerignore.Compiler.
func (pkgfile *Build) CompileDockerignore(output *dockerignore.Output) error {
	output.AllowLocalPath("pkg.yaml")

	return nil
}

// CompileMakefile implements makefile.Compiler.
func (pkgfile *Build) CompileMakefile(output *makefile.Output) error {
	output.VariableGroup(makefile.VariableGroupSourceDateEpoch).
		Variable(makefile.SimpleVariable("INITIAL_COMMIT_SHA", "$(shell git rev-list --max-parents=0 HEAD)")).
		Variable(makefile.SimpleVariable("SOURCE_DATE_EPOCH", "$(shell git log $(INITIAL_COMMIT_SHA) --pretty=%ct)"))

	output.VariableGroup("sync bldr image with pkgfile").
		Variable(makefile.SimpleVariable("BLDR_RELEASE", pkgfile.BldrImageVersion)).
		Variable(makefile.SimpleVariable("BLDR_IMAGE", "ghcr.io/siderolabs/bldr:$(BLDR_RELEASE)")).
		Variable(makefile.SimpleVariable("BLDR", "docker run --rm --user $(shell id -u):$(shell id -g) --volume $(PWD):/src --entrypoint=/bldr $(BLDR_IMAGE) --root=/src"))

	buildArgs := makefile.RecursiveVariable("BUILD_ARGS", "--build-arg=SOURCE_DATE_EPOCH=$(SOURCE_DATE_EPOCH)")

	for _, arg := range pkgfile.ExtraBuildArgs {
		buildArgs.Push(fmt.Sprintf("--build-arg=%s=\"$(%s)\"", arg, arg))
	}

	commonArgs := makefile.RecursiveVariable("COMMON_ARGS", "--file=Pkgfile").
		Push("--provenance=false").
		Push("--sbom=false").
		Push("--progress=$(PROGRESS)").
		Push("--platform=$(PLATFORM)").
		Push("$(BUILD_ARGS)")

	output.VariableGroup(makefile.VariableGroupCommon).
		Variable(makefile.OverridableVariable("REGISTRY", pkgfile.registryOrDefault())).
		Variable(makefile.OverridableVariable("USERNAME", strings.ToLower(pkgfile.meta.GitHubOrganization))).
		Variable(makefile.OverridableVariable("REGISTRY_AND_USERNAME", "$(REGISTRY)/$(USERNAME)")).
		Variable(makefile.OverridableVariable("IMAGE_NAME_SUFFIX", ""))

	output.VariableGroup(makefile.VariableGroupDocker).
		Variable(makefile.SimpleVariable("BUILD", "docker buildx build")).
		Variable(makefile.OverridableVariable("PLATFORM", "linux/amd64,linux/arm64")).
		Variable(makefile.OverridableVariable("ARCHS", "amd64 arm64")).
		Variable(makefile.OverridableVariable("PROGRESS", "auto")).
		Variable(makefile.OverridableVariable("PUSH", "false")).
		Variable(makefile.OverridableVariable("CI_ARGS", "")).
		Variable(makefile.OverridableVariable("WITH_BUILD_DEBUG", "")).
		Variable(buildArgs).
		Variable(commonArgs)

	output.IfTrueCondition("WITH_BUILD_DEBUG").
		Then(
			makefile.SimpleVariable("BUILD", "BUILDX_EXPERIMENTAL=1 docker buildx debug --invoke /bin/sh --on error build"),
		)

	for _, arg := range pkgfile.Makefile.ExtraVariables {
		output.VariableGroup(makefile.VariableGroupExtra).
			Variable(makefile.OverridableVariable(arg.Name, arg.DefaultValue))
	}

	output.Target("target-%").
		Description("Builds the specified target defined in the Pkgfile. The build result will only remain in the build cache.").
		Script(`@$(BUILD) --target=$* $(COMMON_ARGS) $(TARGET_ARGS) $(CI_ARGS) .`)

	output.Target("local-%").
		Description("Builds the specified target defined in the Pkgfile using the local output type. The build result will be output to the specified local destination.").
		Script(`@$(MAKE) target-$* TARGET_ARGS="--output=type=local,dest=$(DEST) $(TARGET_ARGS)"`)

	output.Target("docker-%").
		Description("Builds the specified target defined in the Pkgfile using the docker output type. The build result will be loaded into Docker.").
		Script(`@$(MAKE) target-$* TARGET_ARGS="$(TARGET_ARGS)"`)

	if pkgfile.ReproducibleTargetName != "" {
		output.Target("reproducibility-test").
			Description("Builds the reproducibility test target").
			Script("@$(MAKE) reproducibility-test-local-" + pkgfile.ReproducibleTargetName)
	}

	output.Target("reproducibility-test-local-%").
		Description("Builds the specified target defined in the Pkgfile using the local output type with and without cahce. The build result will be output to the specified local destination").
		Script(reproducibilityTestScript)

	output.Target("$(ARTIFACTS)/bldr").
		Description("Downloads bldr binary.").
		Script(bldrDownloadScript).
		Depends("| $(ARTIFACTS)")

	output.Target("update-checksums").
		Depends("$(ARTIFACTS)/bldr").
		Phony().
		Description("Updates the checksums in the Pkgfile/vars.yaml based on the changed version variables.").
		Script(`@git diff -U0 | $(ARTIFACTS)/bldr update`)

	output.VariableGroup(makefile.VariableGroupTargets).
		Variable(makefile.RecursiveVariable("TARGETS", strings.Join(pkgfile.Targets, "\n")))

	output.Target("all").
		Description("Builds all targets defined.").
		Depends("$(TARGETS)")

	var defaultTarget strings.Builder

	defaultTarget.WriteString("$(TARGETS)")

	for name, targets := range pkgfile.AdditionalTargets {
		targetName := strings.ToUpper(name) + "_TARGETS"
		targetNameVariable := fmt.Sprintf("$(%s)", targetName)
		defaultTarget.WriteString(" " + targetNameVariable)

		output.VariableGroup(makefile.VariableGroupTargets).
			Variable(makefile.RecursiveVariable(targetName, strings.Join(targets, "\n")))

		output.Target(name).
			Description(fmt.Sprintf("Builds all %s targets defined.", name)).
			Depends(targetNameVariable)
	}

	if pkgfile.UseBldrPkgTagResolver {
		output.Target(defaultTarget.String()).
			Script("@$(MAKE) docker-$@ TARGET_ARGS=\"--tag=$(REGISTRY)/$(USERNAME)/$@:$(shell $(ARTIFACTS)/bldr eval --target $@ " +
				"--build-arg TAG=$(TAG) '{{.VERSION}}' 2>/dev/null)$(IMAGE_NAME_SUFFIX) --push=$(PUSH) --metadata-file=$(ARTIFACTS)/$@.metadata.json\"").
			Phony().
			Depends("$(ARTIFACTS)/bldr")
	} else {
		output.Target(defaultTarget.String()).
			Script("@$(MAKE) docker-$@ TARGET_ARGS=\"--tag=$(REGISTRY_AND_USERNAME)/$@:$(TAG)$(IMAGE_NAME_SUFFIX) --push=$(PUSH)\"").
			Phony()
	}

	if pkgfile.UseBldrPkgTagResolver {
		output.Target("push-manifests").
			Description("Creates and pushes multi-arch manifests combining the per-arch images built by the CI build matrix.").
			Script("@for target in " + defaultTarget.String() + "; do \\\n" +
				"\ttag=$$($(ARTIFACTS)/bldr eval --target $$target --build-arg TAG=$(TAG) '{{.VERSION}}' 2>/dev/null); \\\n" +
				"\timages=\"\"; \\\n" +
				"\tfor arch in $(ARCHS); do images=\"$$images $(REGISTRY)/$(USERNAME)/$$target:$$tag-$$arch\"; done; \\\n" +
				"\tdocker buildx imagetools create --tag $(REGISTRY)/$(USERNAME)/$$target:$$tag $$images; \\\n" +
				"done").
			Phony().
			Depends("$(ARTIFACTS)/bldr")
	} else {
		output.Target("push-manifests").
			Description("Creates and pushes multi-arch manifests combining the per-arch images built by the CI build matrix.").
			Script("@for target in " + defaultTarget.String() + "; do \\\n" +
				"\timages=\"\"; \\\n" +
				"\tfor arch in $(ARCHS); do images=\"$$images $(REGISTRY_AND_USERNAME)/$$target:$(TAG)-$$arch\"; done; \\\n" +
				"\tdocker buildx imagetools create --tag $(REGISTRY_AND_USERNAME)/$$target:$(TAG) $$images; \\\n" +
				"done").
			Phony()
	}

	output.Target("deps.svg").
		Description("Generates a dependency graph of the Pkgfile.").
		Script(`@rm -f deps.png`).
		Script(`@$(BLDR) graph $(BUILD_ARGS) | dot -Tsvg -o deps.svg`).
		Phony()

	return nil
}

// CompileGitHubWorkflow implements ghworkflow.Compiler.
func (pkgfile *Build) CompileGitHubWorkflow(output *ghworkflow.Output) error {
	crossBuilder := !pkgfile.DisableCrossBuilder

	output.SetOptionsForPkgs(crossBuilder)

	// archPlatform/archSuffix are only meaningful within the arch matrix (each
	// leg builds its own native platform only and tags it distinctly so the
	// merge-manifests job can combine them into a single multi-arch tag).
	// Without the matrix, PLATFORM/IMAGE_NAME_SUFFIX keep their Makefile
	// defaults (linux/amd64,linux/arm64 built via QEMU emulation, no suffix).
	setArchEnv := func(*ghworkflow.JobStep) {}

	if crossBuilder {
		setArchEnv = func(step *ghworkflow.JobStep) {
			step.SetEnv("PLATFORM", "linux/"+ghworkflow.MatrixArchExpr)
		}
	}

	loginStep := pkgfile.loginStep()

	if err := loginStep.SetConditions("except-pull-request"); err != nil {
		return err
	}

	pushStep := ghworkflow.Step("Push to registry").SetMakeStep("", "PUSH=true")
	setArchEnv(pushStep)

	if crossBuilder {
		pushStep.SetEnv("IMAGE_NAME_SUFFIX", "-"+ghworkflow.MatrixArchExpr)
	}

	if err := pushStep.SetConditions("except-pull-request"); err != nil {
		return err
	}

	buildStep := ghworkflow.Step("Build").SetMakeStep("")
	setArchEnv(buildStep)

	if err := buildStep.SetConditions("on-pull-request"); err != nil {
		return err
	}

	output.AddStep(
		ghworkflow.DefaultJobName,
		buildStep,
	)

	steps := []*ghworkflow.JobStep{
		loginStep,
		pushStep,
	}

	for name := range pkgfile.AdditionalTargets {
		buildStep := ghworkflow.Step("Build " + name).SetMakeStep(name)
		setArchEnv(buildStep)

		if err := buildStep.SetConditions("on-pull-request"); err != nil {
			return err
		}

		output.AddStep(
			ghworkflow.DefaultJobName,
			buildStep,
		)

		pushStep := ghworkflow.Step("Push "+name).SetMakeStep(name, "PUSH=true")
		setArchEnv(pushStep)

		if crossBuilder {
			pushStep.SetEnv("IMAGE_NAME_SUFFIX", "-"+ghworkflow.MatrixArchExpr)
		}

		if err := pushStep.SetConditions("except-pull-request"); err != nil {
			return err
		}

		steps = append(
			steps,
			pushStep,
		)
	}

	output.AddStep(ghworkflow.DefaultJobName, steps...)

	if crossBuilder {
		mergeLoginStep := pkgfile.loginStep()

		mergeJob := &ghworkflow.Job{
			RunsOn:      ghworkflow.NewRunsOnGroupLabel(ghworkflow.PkgsRunner, ""),
			Permissions: ghworkflow.DefaultJobPermissions(),
			Needs:       []string{ghworkflow.DefaultJobName},
			Steps: append(
				ghworkflow.CommonSteps(),
				mergeLoginStep,
				ghworkflow.Step("Push manifests").SetMakeStep("push-manifests"),
			),
		}

		if err := mergeJob.SetConditions("except-pull-request"); err != nil {
			return err
		}

		output.AddJob("merge-manifests", false, mergeJob, nil)
	}

	if pkgfile.ReproducibleTargetName != "" {
		output.AddStep(
			ghworkflow.DefaultJobName,
			ghworkflow.Step("Retrieve PR labels").
				SetID("retrieve-pr-labels").
				SetUsesWithComment(
					"actions/github-script@"+config.GitHubScriptActionRef,
					"version: "+config.GitHubScriptActionVersion,
				).
				SetWith("retries", "3").
				SetWith("script", strings.TrimPrefix(ghworkflow.IssueLabelRetrieveScript, "\n")),
		)

		output.AddOutputs(ghworkflow.DefaultJobName, map[string]string{
			"labels": "${{ steps.retrieve-pr-labels.outputs.result }}",
		})

		output.AddJob("reproducibility", false, &ghworkflow.Job{
			RunsOn: ghworkflow.NewRunsOnGroupLabel(ghworkflow.PkgsRunner, ""),
			If:     "contains(fromJSON(needs.default.outputs.labels || '[]'), 'integration/reproducibility')",
			Needs:  []string{ghworkflow.DefaultJobName},
			Steps:  ghworkflow.DefaultPkgsSteps(true), // reproducibility-test is always a native, single-arch local build
		}, nil)
		output.AddStep("reproducibility", ghworkflow.Step("reproducibility-test").SetMakeStep("reproducibility-test"))

		output.AddSlackNotify("weekly")
		output.AddWorkflow(
			"weekly",
			&ghworkflow.Workflow{
				Name: "weekly",
				// https://docs.github.com/en/actions/using-workflows/workflow-syntax-for-github-actions#example-using-a-fallback-value
				Concurrency: ghworkflow.Concurrency{
					Group:            "${{ github.head_ref || github.run_id }}",
					CancelInProgress: true,
				},
				On: ghworkflow.On{
					Schedule: []ghworkflow.Schedule{
						{
							Cron: "30 1 * * 1",
						},
					},
				},
				Jobs: map[string]*ghworkflow.Job{
					"reproducibility": {
						RunsOn: ghworkflow.NewRunsOnGroupLabel(ghworkflow.PkgsRunner, ""),
						Steps: append(
							ghworkflow.DefaultPkgsSteps(true), // reproducibility-test is always a native, single-arch local build
							ghworkflow.Step("reproducibility-test").SetMakeStep("reproducibility-test"),
						),
					},
				},
			},
		)
	}

	return nil
}

// CompileRenovate implements renovate.Compiler.
func (pkgfile *Build) CompileRenovate(output *renovate.Output) error {
	customManagers := []renovate.CustomManager{
		{
			CustomType:          customTypeRegex,
			ManagerFilePatterns: []string{"/Pkgfile/"},
			MatchStrings: []string{
				renovateMatchStringPkgfile,
			},
			VersioningTemplate: "{{#if versioning}}{{versioning}}{{else}}semver{{/if}}",
		},
		{
			CustomType:          customTypeRegex,
			ManagerFilePatterns: []string{"/Pkgfile/"},
			MatchStrings: []string{
				"ghcr.io\\/siderolabs\\/bldr:(?<currentValue>v.*)",
			},
			DataSourceTemplate: "github-tags",
			DepNameTemplate:    "siderolabs/bldr",
			VersioningTemplate: "semver",
		},
	}

	if pkgfile.UseBldrPkgTagResolver {
		customManagers = slices.Concat(customManagers, []renovate.CustomManager{
			{
				CustomType:          customTypeRegex,
				ManagerFilePatterns: []string{"/vars.yaml/"},
				MatchStrings: []string{
					renovateMatchStringPkgfile,
				},
				VersioningTemplate: "{{#if versioning}}{{versioning}}{{else}}semver{{/if}}",
			},
		})
	}

	output.CustomManagers(customManagers)

	return nil
}
