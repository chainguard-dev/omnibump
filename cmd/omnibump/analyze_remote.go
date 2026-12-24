/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package omnibump

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/chainguard-dev/clog"
	"github.com/chainguard-dev/omnibump/pkg/analyzer"
	"github.com/chainguard-dev/omnibump/pkg/config"
	"github.com/chainguard-dev/omnibump/pkg/languages"
	"github.com/chainguard-dev/omnibump/pkg/languages/golang"
	"github.com/chainguard-dev/omnibump/pkg/languages/java"
	"github.com/chainguard-dev/omnibump/pkg/languages/java/maven"
	"github.com/chainguard-dev/omnibump/pkg/remote"
	"github.com/ghodss/yaml"
	"github.com/google/go-github/v76/github"
	"github.com/spf13/cobra"
)

var (
	// ErrGitRefRequired is returned when a git reference is not provided.
	ErrGitRefRequired = errors.New("git reference required")

	// ErrGitHubTokenRequired is returned when a GitHub token is not provided.
	ErrGitHubTokenRequired = errors.New("GitHub token required")

	// ErrRemoteAnalysisNotImplemented is returned when remote analysis is not implemented for a language.
	ErrRemoteAnalysisNotImplemented = errors.New("remote analysis not yet implemented")

	// ErrNoManifestFilesFound is returned when no manifest files are found.
	ErrNoManifestFilesFound = errors.New("no manifest files found")

	// ErrInvalidGitHubURL is returned when a GitHub URL cannot be parsed.
	ErrInvalidGitHubURL = errors.New("invalid GitHub URL format")

	// errRateLimitExceeded is returned when all retry attempts are exhausted.
	errRateLimitExceeded = errors.New("GitHub API rate limit not resolved after retries")

	// ErrFileContentNil is returned when file content is unexpectedly nil.
	ErrFileContentNil = errors.New("file content is nil")
)

type analyzeRemoteFlags struct {
	ref          string
	language     string
	outputFormat string
	githubToken  string
	depsFile     string
	packages     string
	manifestFile string
}

var analyzeRemoteF analyzeRemoteFlags

func analyzeRemoteCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "analyze-remote <repo-url>",
		Short: "Analyze a remote repository's dependency structure without cloning",
		Long: `Analyze a remote repository to understand how dependencies are defined.
Uses GitHub API to fetch dependency manifest files without requiring a full clone.

Supports Go and Java (Maven and Gradle) projects with automatic language and
manifest file discovery.

Requires a GitHub token (use --github-token flag or set GITHUB_TOKEN environment variable).

Examples:
  # Analyze spiffe/spire at tag v1.10.3
  omnibump analyze-remote https://github.com/spiffe/spire --ref v1.10.3

  # Parse ref from URL
  omnibump analyze-remote https://github.com/spiffe/spire/tree/v1.10.3

  # Check if a package needs updating
  omnibump analyze-remote https://github.com/rancher/rke2 --ref v1.35.0+rke2r1 \
    --packages "golang.org/x/crypto@v0.47.0"

  # Use custom manifest filename (e.g., vendor.mod)
  omnibump analyze-remote https://github.com/moby/moby --ref v28.5.2 \
    --manifest-file vendor.mod

  # Analyze and output as JSON
  omnibump analyze-remote https://github.com/aws/amazon-ssm-agent --ref 3.3.3270.0 --output json`,
		Args: cobra.ExactArgs(1),
		RunE: runAnalyzeRemote,
	}

	f := cmd.Flags()
	f.StringVar(&analyzeRemoteF.ref, "ref", "", "git reference (tag, branch, or commit)")
	f.StringVarP(&analyzeRemoteF.language, "language", "l", "auto", "language to analyze")
	f.StringVar(&analyzeRemoteF.outputFormat, "output", "text", "output format (text, json, yaml)")
	f.StringVar(&analyzeRemoteF.githubToken, "github-token", "", "GitHub token (default: $GITHUB_TOKEN)")
	f.StringVar(&analyzeRemoteF.depsFile, "deps", "", "dependencies file to analyze strategy for")
	f.StringVar(&analyzeRemoteF.packages, "packages", "", "inline package list to analyze (e.g., 'golang.org/x/crypto@v0.47.0')")
	f.StringVar(&analyzeRemoteF.manifestFile, "manifest-file", "", "custom manifest filename to search for (e.g., 'vendor.mod', 'custom.mod')")

	return cmd
}

func runAnalyzeRemote(cmd *cobra.Command, args []string) error {
	ctx := cmd.Context()
	log := clog.FromContext(ctx)

	repoURL := args[0]

	// Parse GitHub URL
	owner, repo, urlRef, err := parseGitHubURL(repoURL)
	if err != nil {
		return fmt.Errorf("failed to parse repository URL: %w", err)
	}

	// Use ref from URL if not specified via flag
	ref := analyzeRemoteF.ref
	if ref == "" && urlRef != "" {
		ref = urlRef
	}

	if ref == "" {
		return fmt.Errorf("%w: use --ref flag or include in URL (e.g., /tree/v1.0.0)", ErrGitRefRequired)
	}

	// Get GitHub token (the unauthenticated API allows only 60 requests/hour,
	// and multi-module repos need one content request per manifest)
	token := analyzeRemoteF.githubToken
	if token == "" {
		token = os.Getenv("GITHUB_TOKEN")
	}
	if token == "" {
		return fmt.Errorf("%w: set GITHUB_TOKEN environment variable (e.g., export GITHUB_TOKEN=$(gh auth token)) or use --github-token flag", ErrGitHubTokenRequired)
	}

	// Create GitHub client and fetcher
	githubClient := newGitHubClient(token)
	fetcher := remote.NewGitHubFetcher(githubClient)

	// Create repository reference
	repoRef := remote.RepositoryRef{
		Owner: owner,
		Repo:  repo,
		Ref:   ref,
	}

	log.Infof("Analyzing remote repository: %s/%s@%s", repoRef.Owner, repoRef.Repo, repoRef.Ref)

	// Determine manifest patterns and analyzer based on language.
	var manifestPatterns []string
	var projectAnalyzer analyzer.Analyzer

	var detectedPaths []string
	lang := analyzeRemoteF.language
	if lang == "auto" || lang == "" {
		var err error
		lang, detectedPaths, err = detectRemoteLanguage(ctx, fetcher, repoRef)
		if err != nil {
			return fmt.Errorf("could not detect language: %w (use --language to specify)", err)
		}
		log.Infof("Detected language: %s", lang)
	}

	switch lang {
	case "go":
		// If custom manifest file specified, use only that
		if analyzeRemoteF.manifestFile != "" {
			manifestPatterns = []string{analyzeRemoteF.manifestFile}
			log.Infof("Using custom manifest file: %s", analyzeRemoteF.manifestFile)
		} else {
			// Search for both standard and alternative Go module files
			manifestPatterns = []string{"go.mod", "vendor.mod"}
		}
		projectAnalyzer = &golang.GolangAnalyzer{}
	case languageJava, "maven", "gradle":
		a, patterns, err := resolveJavaRemoteAnalyzer(ctx, fetcher, repoRef, detectedPaths)
		if err != nil {
			return err
		}
		projectAnalyzer = a
		manifestPatterns = patterns
	default:
		return fmt.Errorf("%w for language: %s", ErrRemoteAnalysisNotImplemented, lang)
	}

	// Search for manifest files with fallback
	files, err := searchManifestFilesWithFallback(ctx, fetcher, repoRef, manifestPatterns, lang)
	if err != nil {
		return err
	}

	log.Infof("Found %d manifest file(s)", len(files))

	// Convert to map for analyzer
	fileMap := make(map[string][]byte)
	for _, f := range files {
		fileMap[f.Path] = f.Content
		log.Debugf("  - %s (%d bytes)", f.Path, len(f.Content))
	}

	// Perform remote analysis
	result, err := projectAnalyzer.AnalyzeRemote(ctx, fileMap)
	if err != nil {
		return fmt.Errorf("remote analysis failed: %w", err)
	}

	log.Infof("Analysis complete: analyzed %d file(s)", len(result.FileAnalyses))

	// If packages are provided, recommend update strategy
	var strategies map[string]*analyzer.Strategy
	if analyzeRemoteF.depsFile != "" || analyzeRemoteF.packages != "" {
		var err error
		strategies, err = loadRemoteDepsAndRecommendStrategies(ctx, projectAnalyzer, result, analyzeRemoteF.depsFile, analyzeRemoteF.packages)
		if err != nil {
			return err
		}
	}

	// Output results
	if err := outputRemoteAnalysisResults(result, strategies, analyzeRemoteF.outputFormat); err != nil {
		return err
	}

	return nil
}

// detectRemoteLanguage lists all file paths via the Git Tree API and detects
// the language from those paths. It also returns the listed paths so callers
// can reuse them (e.g. to pick a Java build tool) without a second tree fetch.
// Returns an error when no language is detected.
func detectRemoteLanguage(ctx context.Context, fetcher *remote.GitHubFetcher, repoRef remote.RepositoryRef) (string, []string, error) {
	paths, err := fetcher.ListFilePaths(ctx, repoRef)
	if err != nil {
		return "", nil, fmt.Errorf("failed to list repository files: %w", err)
	}
	lang := languages.DetectLanguageFromPaths(paths)
	if lang == "" {
		return "", nil, fmt.Errorf("%w in repository %s/%s", languages.ErrNoLanguageDetected, repoRef.Owner, repoRef.Repo)
	}
	return lang, paths, nil
}

// resolveJavaRemoteAnalyzer picks the Maven or Gradle analyzer and its
// tool-specific manifest patterns for a remote Java repository, based on the
// repository's file paths. knownPaths is reused when available (from language
// auto-detection); otherwise the paths are listed here. When no Java build tool
// can be identified it falls back to Maven, preserving prior behaviour.
func resolveJavaRemoteAnalyzer(ctx context.Context, fetcher *remote.GitHubFetcher, repoRef remote.RepositoryRef, knownPaths []string) (analyzer.Analyzer, []string, error) {
	log := clog.FromContext(ctx)

	paths := knownPaths
	if len(paths) == 0 {
		var err error
		paths, err = fetcher.ListFilePaths(ctx, repoRef)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to list repository files: %w", err)
		}
	}

	tool := java.DetectBuildToolFromPaths(paths)
	if tool == nil {
		log.Debugf("No Java build tool identified from paths; defaulting to Maven")
		tool = &maven.Maven{}
	} else {
		log.Infof("Detected Java build tool: %s", tool.Name())
	}
	return tool.GetAnalyzer(), tool.GetManifestFiles(), nil
}

// searchManifestFilesWithFallback searches for manifest files with prioritization
// For Go, it searches for go.mod and vendor.mod. If both exist in the same directory,
// go.mod is prioritized.
func searchManifestFilesWithFallback(ctx context.Context, fetcher *remote.GitHubFetcher, repoRef remote.RepositoryRef, patterns []string, language string) ([]remote.RemoteFile, error) {
	log := clog.FromContext(ctx)

	// Search for all patterns
	log.Infof("Searching for manifest files: %v", patterns)
	files, err := fetcher.SearchFiles(ctx, repoRef, patterns)
	if err != nil {
		return nil, fmt.Errorf("failed to search files: %w", err)
	}

	if len(files) == 0 {
		return nil, fmt.Errorf("%w for language: %s (tried: %v)", ErrNoManifestFilesFound, language, patterns)
	}

	// For Go projects, prioritize go.mod over vendor.mod when both exist in same directory
	if language == "go" && len(files) > 1 {
		files = prioritizeGoModFiles(files)
	}

	log.Infof("Found %d manifest file(s)", len(files))
	return files, nil
}

// prioritizeGoModFiles filters files to prefer go.mod over vendor.mod in the same directory.
// loadRemoteDepsAndRecommendStrategies loads dependencies and recommends strategies for each file.
func loadRemoteDepsAndRecommendStrategies(ctx context.Context, projectAnalyzer analyzer.Analyzer, result *analyzer.RemoteAnalysisResult, depsFile, packages string) (map[string]*analyzer.Strategy, error) {
	log := clog.FromContext(ctx)

	var deps []analyzer.Dependency
	if depsFile != "" {
		cfg, err := config.LoadConfig(ctx, depsFile)
		if err != nil {
			return nil, fmt.Errorf("failed to load deps file: %w", err)
		}
		deps = convertPackagesToAnalyzerDeps(cfg.Packages)
	} else {
		pkgs, err := config.ParseInlinePackages(packages)
		if err != nil {
			return nil, fmt.Errorf("failed to parse packages: %w", err)
		}
		deps = convertPackagesToAnalyzerDeps(pkgs)
	}

	log.Infof("Checking %d package(s) for update recommendations", len(deps))

	// Get strategy recommendation for each file
	strategies := make(map[string]*analyzer.Strategy)
	for _, fa := range result.FileAnalyses {
		strategy, err := projectAnalyzer.RecommendStrategy(ctx, fa.Analysis, deps)
		if err != nil {
			log.Warnf("Failed to recommend strategy for %s: %v", fa.FilePath, err)
			continue
		}
		strategies[fa.FilePath] = strategy
	}
	return strategies, nil
}

func prioritizeGoModFiles(files []remote.RemoteFile) []remote.RemoteFile {
	// Build a map of directory -> files
	dirFiles := make(map[string][]remote.RemoteFile)
	for _, f := range files {
		dir := filepath.Dir(f.Path)
		dirFiles[dir] = append(dirFiles[dir], f)
	}

	// For each directory, if both go.mod and vendor.mod exist, keep only go.mod
	var result []remote.RemoteFile
	for _, filesInDir := range dirFiles {
		if len(filesInDir) == 1 {
			result = append(result, filesInDir[0])
			continue
		}

		// Check if both go.mod and vendor.mod exist
		hasGoMod := false
		hasVendorMod := false
		var goModFile remote.RemoteFile

		for _, f := range filesInDir {
			base := filepath.Base(f.Path)
			switch base {
			case "go.mod":
				hasGoMod = true
				goModFile = f
			case "vendor.mod":
				hasVendorMod = true
			}
		}

		// If both exist, prefer go.mod
		if hasGoMod && hasVendorMod {
			result = append(result, goModFile)
		} else {
			// Add all files from this directory
			result = append(result, filesInDir...)
		}
	}

	return result
}

// parseGitHubURL parses a GitHub URL and returns owner, repo, and optional ref
// Supports formats:
//   - https://github.com/owner/repo
//   - https://github.com/owner/repo.git
//   - https://github.com/owner/repo/tree/ref
//   - github.com/owner/repo
func parseGitHubURL(url string) (owner, repo, ref string, err error) {
	// Remove protocol
	url = strings.TrimPrefix(url, "https://")
	url = strings.TrimPrefix(url, "http://")
	url = strings.TrimPrefix(url, "git://")

	// Remove trailing .git
	url = strings.TrimSuffix(url, ".git")

	// Match github.com/owner/repo or github.com/owner/repo/tree/ref
	re := regexp.MustCompile(`^github\.com/([^/]+)/([^/]+)(?:/tree/(.+))?$`)
	matches := re.FindStringSubmatch(url)

	if len(matches) < 3 {
		return "", "", "", fmt.Errorf("%w: %s", ErrInvalidGitHubURL, url)
	}

	owner = matches[1]
	repo = matches[2]
	if len(matches) > 3 {
		ref = strings.TrimSuffix(matches[3], "/")
	}

	return owner, repo, ref, nil
}

func outputRemoteAnalysisResults(result *analyzer.RemoteAnalysisResult, strategies map[string]*analyzer.Strategy, format string) error {
	switch format {
	case "json":
		return outputRemoteJSON(result, strategies)
	case "yaml":
		return outputRemoteYAML(result, strategies)
	case "text":
		return outputRemoteText(result, strategies)
	default:
		return fmt.Errorf("%w: %s", ErrUnsupportedOutputFormat, format)
	}
}

func outputRemoteText(result *analyzer.RemoteAnalysisResult, strategies map[string]*analyzer.Strategy) error {
	fmt.Println()
	fmt.Println("Remote Dependency Analysis")
	fmt.Println("==========================")
	fmt.Println()

	fmt.Printf("Language: %s\n", result.Language)

	// Show the detected build tool, if present
	if buildTool, ok := result.Metadata["buildTool"].(string); ok {
		fmt.Printf("Build Tool: %s\n", buildTool)
	}

	fmt.Printf("Files analyzed: %d\n", len(result.FileAnalyses))
	fmt.Println()

	for i, fa := range result.FileAnalyses {
		fmt.Printf("File %d: %s\n", i+1, fa.FilePath)
		fmt.Println("-------------------")

		analysis := fa.Analysis
		fmt.Printf("  Total dependencies: %d\n", len(analysis.Dependencies))

		// Count direct vs indirect
		directCount := 0
		indirectCount := 0
		replacedCount := 0
		for _, dep := range analysis.Dependencies {
			if dep.UpdateStrategy == "replace" {
				replacedCount++
			}
			if dep.Transitive {
				indirectCount++
			} else {
				directCount++
			}
		}

		fmt.Printf("  Direct: %d, Indirect: %d, Replaced: %d\n", directCount, indirectCount, replacedCount)

		// Show Go version if available
		if goVer, ok := analysis.Metadata["goVersion"].(string); ok {
			fmt.Printf("  Go version: %s\n", goVer)
		}

		fmt.Println()

		// Show strategy or full dependency + property listing
		if strategies != nil {
			printFileStrategy(fa, analysis, strategies)
		} else if len(analysis.Dependencies) > 0 {
			printDependencies(analysis)
		}
	}

	// Summary
	totalDeps := 0
	for _, fa := range result.FileAnalyses {
		totalDeps += len(fa.Analysis.Dependencies)
	}
	fmt.Printf("Summary: %d files, %d total dependencies\n", len(result.FileAnalyses), totalDeps)

	return nil
}

func outputRemoteJSON(result *analyzer.RemoteAnalysisResult, strategies map[string]*analyzer.Strategy) error {
	output := map[string]any{
		analysisKey: result,
	}
	if len(strategies) > 0 {
		output["strategies"] = strategies
	}

	data, err := json.MarshalIndent(output, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal JSON: %w", err)
	}
	fmt.Println(string(data))
	return nil
}

func outputRemoteYAML(result *analyzer.RemoteAnalysisResult, strategies map[string]*analyzer.Strategy) error {
	output := map[string]any{
		analysisKey: result,
	}
	if len(strategies) > 0 {
		output["strategies"] = strategies
	}

	data, err := yaml.Marshal(output)
	if err != nil {
		return fmt.Errorf("failed to marshal YAML: %w", err)
	}
	fmt.Println(string(data))
	return nil
}

// Simple GitHub client for remote analysis.
type githubClient struct {
	client *github.Client
}

func newGitHubClient(token string) *githubClient {
	var httpClient *http.Client
	if token != "" {
		httpClient = &http.Client{
			Transport: &tokenTransport{token: token},
		}
	} else {
		httpClient = &http.Client{}
	}

	return &githubClient{
		client: github.NewClient(httpClient),
	}
}

// tokenTransport adds Authorization header to requests.
type tokenTransport struct {
	token string
}

func (t *tokenTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// Only add Authorization header for GitHub API requests to prevent
	// token leakage via cross-host redirects
	if req.URL.Host == "api.github.com" {
		req.Header.Set("Authorization", "Bearer "+t.token)
	}
	return http.DefaultTransport.RoundTrip(req)
}

// maxRateLimitRetries is the number of attempts for a GitHub API call before
// giving up on rate-limit recovery.
const maxRateLimitRetries = 3

// waitForRateLimit checks whether err is a rate-limit error and, if so, waits
// until the reset window and returns nil so the caller can retry.
// Returns the original error when it is not a rate-limit error or all retries
// are exhausted, and the context error when the context is cancelled.
func waitForRateLimit(ctx context.Context, err error, attempt, maxRetries int) error {
	var rateErr *github.RateLimitError
	if !errors.As(err, &rateErr) {
		return err
	}
	if attempt >= maxRetries-1 {
		return err
	}
	waitUntil := time.Until(rateErr.Rate.Reset.Time)
	if waitUntil < 0 {
		waitUntil = 0
	}
	// Add a small buffer so we don't immediately hit the next window.
	waitUntil += 2 * time.Second
	clog.FromContext(ctx).Warnf("GitHub API rate limited, retrying after %s (attempt %d/%d)", waitUntil.Round(time.Second), attempt+1, maxRetries)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(waitUntil):
		return nil
	}
}

func (c *githubClient) GetFileContent(ctx context.Context, owner, repo, path, ref string) ([]byte, error) {
	opts := &github.RepositoryContentGetOptions{
		Ref: ref,
	}

	for attempt := range maxRateLimitRetries {
		fileContent, _, _, err := c.client.Repositories.GetContents(ctx, owner, repo, path, opts)
		if err != nil {
			if retryErr := waitForRateLimit(ctx, err, attempt, maxRateLimitRetries); retryErr != nil {
				return nil, fmt.Errorf("get file content failed: %w", retryErr)
			}
			continue
		}

		if fileContent == nil {
			return nil, ErrFileContentNil
		}

		content, err := fileContent.GetContent()
		if err != nil {
			return nil, fmt.Errorf("failed to decode content: %w", err)
		}

		return []byte(content), nil
	}
	return nil, errRateLimitExceeded
}

func (c *githubClient) ListFilePaths(ctx context.Context, owner, repo, ref string) ([]string, error) {
	for attempt := range maxRateLimitRetries {
		tree, _, err := c.client.Git.GetTree(ctx, owner, repo, ref, true)
		if err != nil {
			if retryErr := waitForRateLimit(ctx, err, attempt, maxRateLimitRetries); retryErr != nil {
				return nil, fmt.Errorf("failed to get git tree: %w", retryErr)
			}
			continue
		}

		paths := make([]string, 0, len(tree.Entries))
		for _, entry := range tree.Entries {
			if entry.GetType() == "blob" && entry.Path != nil {
				paths = append(paths, *entry.Path)
			}
		}
		return paths, nil
	}
	return nil, errRateLimitExceeded
}

// printFileStrategy prints the update strategy for a specific file.
func printFileStrategy(fa analyzer.FileAnalysis, analysis *analyzer.AnalysisResult, strategies map[string]*analyzer.Strategy) {
	strategy, ok := strategies[fa.FilePath]
	if !ok {
		return
	}

	fmt.Println("  Update Strategy:")
	fmt.Println("  ----------------")

	if len(strategy.DirectUpdates) > 0 {
		fmt.Println("  Direct Updates:")
		for _, dep := range strategy.DirectUpdates {
			if depInfo, exists := analysis.Dependencies[dep.Name]; exists {
				fmt.Printf("    %s: %s -> %s\n", dep.Name, depInfo.Version, dep.Version)
			} else {
				fmt.Printf("    %s: (not found) -> %s\n", dep.Name, dep.Version)
			}
		}
	}

	if len(strategy.PropertyUpdates) > 0 {
		fmt.Println("  Property Updates:")
		for prop, version := range strategy.PropertyUpdates {
			currentValue := analysis.Properties[prop]
			if currentValue != "" {
				fmt.Printf("    %s: %s -> %s\n", prop, currentValue, version)
			} else {
				fmt.Printf("    %s: (new) -> %s\n", prop, version)
			}
		}
	}

	if len(strategy.Warnings) > 0 {
		fmt.Println("  Warnings:")
		for _, warning := range strategy.Warnings {
			fmt.Printf("    ⚠ %s\n", warning)
		}
	}
	fmt.Println()
}

// printDependencies prints all dependencies and properties for a file analysis,
// mirroring the output of the local `analyze` command.
func printDependencies(analysis *analyzer.AnalysisResult) {
	// Properties section (Maven/Java).
	if len(analysis.PropertyUsage) > 0 {
		fmt.Println("  Property Usage:")
		fmt.Println("  ---------------")
		for prop, count := range analysis.PropertyUsage {
			currentValue := analysis.Properties[prop]
			source := analysis.PropertySources[prop]
			suffix := ""
			if source != "" {
				suffix = fmt.Sprintf(" [manifest: %s]", source)
			}
			if currentValue != "" {
				fmt.Printf("    %s = %s (used by %d dependencies)%s\n", prop, currentValue, count, suffix)
			} else {
				fmt.Printf("    %s (used by %d dependencies) - NOT DEFINED\n", prop, count)
			}
		}
		fmt.Println()
	}

	// Full dependency list.
	fmt.Println("  Dependencies:")
	for name, dep := range analysis.Dependencies {
		flags := ""
		if dep.Transitive {
			flags += " (indirect)"
		}
		if dep.UpdateStrategy == "replace" {
			if replacedWith, ok := dep.Metadata["replacedWith"].(string); ok {
				flags += fmt.Sprintf(" [replaced with %s]", replacedWith)
			}
		}
		if dep.UsesProperty && dep.PropertyName != "" {
			flags += fmt.Sprintf(" (via %s)", dep.PropertyName)
		}
		fmt.Printf("    - %s@%s%s\n", name, dep.Version, flags)
	}
	fmt.Println()
}
