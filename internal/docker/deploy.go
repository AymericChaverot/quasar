package docker

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"github.com/moby/moby/client"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/moby/go-archive"
	"github.com/moby/moby/api/types/build"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/api/types/registry"

	"quasar/internal/db"
	"quasar/internal/event"
	"quasar/internal/notify"
)

const (
	// deployTimeout is there to end a deploy that hangs, not one that is slow:
	// a stack compiling Rust on a small server can take over half an hour.
	deployTimeout = 60 * time.Minute
	keepBuilds    = 4 // git-built images kept per app for rollback

	// readyTimeout bounds how long a new container gets to start serving
	// before the deploy is failed and the previous container kept.
	readyTimeout = 90 * time.Second
	// settleDelay is how long a container with no health path must stay up to
	// count as deployed — enough to catch an image that exits immediately.
	settleDelay = 5 * time.Second
)

var readyClient = &http.Client{Timeout: 5 * time.Second}

// DeployAsync rebuilds the app's containers from what is already on the
// server: the image already pulled, the source already cloned. It is what
// applies a configuration change — new env vars, new limits, new Traefik
// middlewares — without also moving the app onto code nobody has reviewed.
//
// It runs in the background, is recorded in the deployment history and
// notifies on failure. The UI polls Deploying().
func (c *Client) DeployAsync(a *db.App, source string) {
	c.runAsync(a, source, c.deployPlanFor(a), func(ctx context.Context) (string, error) {
		return c.deploy(ctx, a, false)
	})
}

// UpdateAsync fetches the newest version of the app first — a git pull, an
// image pull, a compose pull — and then deploys it. This is the one that
// changes what the app runs.
func (c *Client) UpdateAsync(a *db.App, source string) {
	c.runAsync(a, source, c.deployPlanFor(a), func(ctx context.Context) (string, error) {
		return c.deploy(ctx, a, true)
	})
}

// RollbackAsync redeploys a previously used image tag.
func (c *Client) RollbackAsync(a *db.App, tag string) {
	c.runAsync(a, "rollback", imagePlan, func(ctx context.Context) (string, error) {
		if err := c.EnsureAppDirs(a); err != nil {
			return tag, err
		}
		// Local build tags still exist on the daemon; registry refs need a pull.
		pull := !strings.HasPrefix(tag, buildTagPrefix(a.ID)+":")
		return tag, c.deployImage(ctx, a, tag, pull)
	})
}

// RollbackComposeAsync puts a stack back on the compose file one of its earlier
// deployments ran.
//
// A stack has no single image tag to go back to — it is several images, and the
// file that names them may itself have changed since. So the thing gone back to
// is the file, and going back means what an edit means: the application's own
// copy is replaced, and then it is deployed. That is deliberate. A rollback
// that ran the old file without storing it would be undone by the next ordinary
// redeploy, silently, and the page would go on showing the compose that is not
// running.
//
// The env file is not touched. It is edited on its own, it holds the passwords
// the running containers already have, and rolling it back with the compose
// would reset credentials the stack's volumes still expect.
func (c *Client) RollbackComposeAsync(a *db.App, depID int64) {
	c.runAsync(a, "rollback", composePlan, func(ctx context.Context) (string, error) {
		compose, err := db.DeploymentCompose(c.dbc, c.keyring, a.ID, depID)
		if err != nil {
			return "", fmt.Errorf("reading the compose file of deployment %d: %w", depID, err)
		}
		if err := db.UpdateAppCompose(c.dbc, c.keyring, a.ID, compose); err != nil {
			return "", fmt.Errorf("storing the compose file to go back to: %w", err)
		}
		// The in-memory copy too, since what is written to disk below and what
		// the deploy reads are both taken from it.
		a.ComposeYAML = compose
		if err := c.EnsureAppDirs(a); err != nil {
			return "", err
		}
		return c.deploy(ctx, a, false)
	})
}

// The steps each kind of deploy runs, and what each is worth on the progress
// bar. A stack has no health check to wait on — Quasar does not know which of
// its containers is the app — so what a single container spends waiting to
// serve, a stack spends being brought up.
var (
	imagePlan = []deployPhase{
		{phaseFetch, "Pulling the image", 45},
		{phaseStart, "Starting the container", 30},
		{phaseHealth, "Waiting for it to serve", 25},
	}
	gitImagePlan = []deployPhase{
		{phaseFetch, "Fetching the repository", 12},
		{phaseBuild, "Building the image", 48},
		{phaseStart, "Starting the container", 20},
		{phaseHealth, "Waiting for it to serve", 20},
	}
	gitStackPlan = []deployPhase{
		{phaseFetch, "Fetching the repository", 12},
		{phaseBuild, "Building the stack", 53},
		{phaseStart, "Starting the stack", 35},
	}
	composePlan = []deployPhase{
		{phaseFetch, "Pulling images", 25},
		{phaseBuild, "Building the stack", 40},
		{phaseStart, "Starting the stack", 35},
	}
	// An uploaded folder is already on disk by the time its deploy starts, so
	// there is nothing to fetch.
	localImagePlan = []deployPhase{
		{phaseBuild, "Building the image", 55},
		{phaseStart, "Starting the container", 22},
		{phaseHealth, "Waiting for it to serve", 23},
	}
	localStackPlan = []deployPhase{
		{phaseBuild, "Building the stack", 60},
		{phaseStart, "Starting the stack", 40},
	}
)

// deployPlanFor is the sequence of steps a deploy of this app will run.
//
// A git app with nothing checked out yet cannot say which of the two it is, and
// is planned as the single-container build: it is the commoner shape, and being
// wrong costs a bar that finishes a step early rather than one that lies about
// having more to do.
func (c *Client) deployPlanFor(a *db.App) []deployPhase {
	switch {
	case a.DeployType == "compose":
		return composePlan
	case !a.BuildsFromSource():
		return imagePlan
	}
	stack := c.GitBuildFor(a).Mode == db.GitBuildCompose
	switch {
	case a.DeployType == "local" && stack:
		return localStackPlan
	case a.DeployType == "local":
		return localImagePlan
	case stack:
		return gitStackPlan
	default:
		return gitImagePlan
	}
}

func (c *Client) runAsync(a *db.App, source string, plan []deployPhase, fn func(ctx context.Context) (string, error)) {
	// The compose file this deploy is about to run, kept so it can be gone
	// back to. Only for a stack whose file Quasar owns: a git stack runs the
	// file in its checkout, and going back to that is going back to a commit,
	// which is a different question with a different answer.
	var snapshot string
	if a.DeployType == "compose" {
		snapshot = a.ComposeYAML
	}
	depID := db.StartDeployment(c.dbc, c.keyring, a.ID, source, snapshot)
	run := c.deployRunFor(a.ID)
	run.start(plan)
	c.note(a.ID, "%s: %s", a.Name, source)
	go func() {
		started := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), deployTimeout)
		defer cancel()
		tag, err := fn(ctx)
		took := time.Since(started).Round(time.Second)
		if err != nil {
			event.Error("deploy", a.Name, "failed after "+took.String(), deployCause(source), err.Error())
			if recErr := db.FinishDeployment(c.dbc, depID, "failed", err.Error(), tag); recErr != nil {
				log.Printf("deploy %s: recording the failure: %v", a.ID, recErr)
			}
			notify.Raise(c.dbc, notify.Alert{Kind: notify.KindErr, Title: a.Name + " failed to deploy",
				Text: "The version before keeps running. The deploy log is on the application's page.", Detail: err.Error(), Link: "/apps/" + a.ID})
			c.note(a.ID, "deploy failed after %s: %v", took, err)
			run.finish(err.Error())
			return
		}
		event.Info("deploy", a.Name, "deployed in "+took.String(), tag, deployCause(source))
		if err := db.FinishDeployment(c.dbc, depID, "success", "", tag); err != nil {
			log.Printf("deploy %s: recording the success: %v", a.ID, err)
		}
		c.note(a.ID, "deployed in %s", took)
		run.finish("")
	}()
}

// deployCause says, for the event log, what set a deploy off.
func deployCause(source string) string {
	switch source {
	case "manual":
		return "redeployed"
	case "update":
		return "updated"
	case "create":
		return "first deploy"
	case "source":
		return "source changed"
	case "api":
		return "from the API"
	case "upload":
		return "from an uploaded folder"
	case "webhook":
		return "from a webhook"
	case "rollback":
		return "rolled back"
	}
	if station, ok := strings.CutPrefix(source, "station "); ok {
		return "by station " + station
	}
	return source
}

// deploy runs the full deployment for the app's type and returns the image tag
// that ended up running (empty for compose apps). fetch decides whether it
// first goes and gets the newest version from the registry or the repository.
func (c *Client) deploy(ctx context.Context, a *db.App, fetch bool) (string, error) {
	if err := c.EnsureAppDirs(a); err != nil {
		return "", fmt.Errorf("app dirs: %w", err)
	}
	switch a.DeployType {
	case "image":
		return a.ImageRef, c.deployImage(ctx, a, a.ImageRef, fetch)
	case "git":
		return c.deployGit(ctx, a, fetch)
	case "compose":
		return "", c.deployCompose(ctx, a, fetch)
	case "local":
		// The newest version is whatever was uploaded last, already on disk;
		// fetch only pulls the images a stack names.
		return c.deployLocal(ctx, a, fetch)
	default:
		return "", fmt.Errorf("unknown deploy type %q", a.DeployType)
	}
}

// pullReporter turns an image pull's progress into the deploy's bar.
//
// The daemon reports several times a second and the pane would be unreadable
// with a line each, so only the change from downloading to unpacking is written
// down; the rest of what it says is the percentage, which belongs on the bar
// and not in the log.
func (c *Client) pullReporter(appID string) func(PullStatus) {
	said := ""
	return func(p PullStatus) {
		if p.Total > 0 {
			c.progress(appID, float64(p.Current)/float64(p.Total))
		}
		if p.Phase != "" && p.Phase != said {
			said = p.Phase
			c.note(appID, "%s layers…", strings.ToLower(p.Phase))
		}
	}
}

// registryAuth returns the base64 auth header for a reference's registry,
// or "" when no credentials are stored for it.
func (c *Client) registryAuth(ref string) string {
	reg := db.RegistryFor(c.dbc, refRegistry(ref))
	if reg == nil {
		return ""
	}
	buf, _ := json.Marshal(registry.AuthConfig{
		Username:      reg.Username,
		Password:      reg.Secret,
		ServerAddress: reg.Server,
	})
	return base64.URLEncoding.EncodeToString(buf)
}

// deployImage brings up a new container for the app and retires the one it
// replaces only once the new one is serving. Removing the old container first
// — as this used to — meant every redeploy dropped requests, and a bad image
// or a container that died on startup left the app with no container at all
// and nothing to roll back to.
func (c *Client) deployImage(ctx context.Context, a *db.App, imageRef string, pull bool) error {
	// A deploy that was told not to fetch still cannot run an image that is not
	// there: a first deploy, an image pruned for disk, a restored install. The
	// alternative is the daemon failing later with "No such image".
	if !pull {
		if _, err := c.api.ImageInspect(ctx, imageRef); err != nil {
			pull = true
		}
	}
	if pull {
		c.stage(a.ID, phaseFetch)
		c.note(a.ID, "pulling %s", imageRef)
		rc, err := c.api.ImagePull(ctx, imageRef, client.ImagePullOptions{RegistryAuth: c.registryAuth(imageRef)})
		if err != nil {
			return fmt.Errorf("pull %s: %w", imageRef, err)
		}
		// The daemon accepts the request before it knows whether the pull can
		// succeed and reports a bad tag or a rejected credential inside the
		// stream, so draining it without reading is how a deploy ended up
		// failing later with a confusing "No such image".
		if err := drainPull(rc, c.pullReporter(a.ID)); err != nil {
			return fmt.Errorf("pull %s: %w", imageRef, err)
		}
	}

	c.stage(a.ID, phaseStart)

	// Read after the pull, so a deploy that moves the app to a new port is
	// routed at the port of the image it is actually starting.
	port, why := servedPort(a.Port, c.imageExposedPorts(ctx, imageRef))
	if why != "" {
		c.note(a.ID, "%s", why)
	}

	previous := c.appContainers(ctx, a.ID)

	// Two containers writing one data directory at the same time can corrupt
	// it, so an app with a data mount has its old container stopped before the
	// replacement starts: a few seconds of downtime, but the old container is
	// still there to bring back. Only stateless apps truly overlap.
	overlap := a.DataMount == ""
	var stopped []string
	if !overlap {
		for _, ct := range previous {
			if ct.State == "running" {
				stopped = append(stopped, ct.ID)
			}
		}
		for _, id := range stopped {
			// A container that will not stop is why the new one will fail to
			// bind its port a moment from now, so the reason belongs in the log
			// before that happens.
			if _, err := c.api.ContainerStop(ctx, id, client.ContainerStopOptions{}); err != nil {
				event.Warning("deploy", a.Name, "the previous container "+id[:12]+" will not stop", err.Error())
			}
		}
	}

	// Cleanup must not inherit a cancelled deploy context, or a timed-out
	// deploy would leave the app down — the exact failure this rewrite exists
	// to prevent.
	rollback := func() {
		undo := context.WithoutCancel(ctx)
		for _, id := range stopped {
			// The rollback is the last thing standing between a failed deploy
			// and an app that is simply down. If it does not work, that is the
			// single most important line in the log.
			if _, err := c.api.ContainerStart(undo, id, client.ContainerStartOptions{}); err != nil {
				event.Error("deploy", a.Name, "ROLLBACK FAILED: container "+id[:12]+" is still stopped", err.Error())
			}
		}
	}

	hostCfg := &container.HostConfig{
		RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyUnlessStopped},
		Resources:     appResources(a),
	}
	if a.DataMount != "" {
		hostCfg.Binds = []string{c.hostDataDir(a.ID) + ":" + a.DataMount}
	}

	name := deployContainerName(a.ID)
	created, err := c.create(ctx,
		&container.Config{
			Image:  imageRef,
			Env:    envLines(a.EnvContent),
			Labels: c.traefikLabelsPort(a, port),
		},
		hostCfg,
		&network.NetworkingConfig{
			EndpointsConfig: map[string]*network.EndpointSettings{
				// The alias is how anything on the network keeps addressing
				// the app by one stable name across deploys.
				c.network: {Aliases: []string{ContainerName(a.ID)}},
			},
		},
		name)
	if err != nil {
		rollback()
		return fmt.Errorf("create container: %w", err)
	}
	if _, err := c.api.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		c.removeContainer(context.WithoutCancel(ctx), created.ID)
		rollback()
		return fmt.Errorf("start container: %w", err)
	}
	c.note(a.ID, "started %s from %s", name, imageRef)
	if err := c.waitServing(ctx, a, name, created.ID, port); err != nil {
		c.removeContainer(context.WithoutCancel(ctx), created.ID)
		rollback()
		return err
	}

	// The new container is serving; everything older can go, including any
	// leftovers from an interrupted deploy.
	done := context.WithoutCancel(ctx)
	for _, ct := range previous {
		c.removeContainer(done, ct.ID)
	}
	if len(previous) > 0 {
		c.note(a.ID, "retired %d %s", len(previous), plural(len(previous), "container", "containers"))
	}
	return nil
}

// plural picks the word that agrees with a count.
func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// waitServing blocks until a freshly started container is actually serving, so
// deployImage knows whether it is safe to retire the container it replaces.
//
// An app with a health path is probed directly by its per-deploy container
// name — not by the shared alias, which would round-robin onto the container
// being replaced and pass even if the new one is broken. Without a health path
// the most we can verify is that it did not exit on startup.
//
// It probes the port the container was labelled with rather than the app's
// configured one, so the check and Traefik agree on where the app serves.
func (c *Client) waitServing(ctx context.Context, a *db.App, name, id string, port int) error {
	probeURL := ""
	if a.HealthPath != "" && port > 0 {
		probeURL = fmt.Sprintf("http://%s:%d%s", name, port, a.HealthPath)
	}

	c.stage(a.ID, phaseHealth)
	if probeURL == "" {
		c.note(a.ID, "watching it stay up for %s", settleDelay)
	} else {
		c.note(a.ID, "probing %s until it answers", a.HealthPath)
	}

	// Nothing here knows how long the app needs, only how long it is allowed, so
	// the step is measured against the deadline it is actually held to: the
	// settle delay when that is all there is to wait out, the probe timeout when
	// the app has a health path to answer on.
	budget := readyTimeout
	if probeURL == "" {
		budget = settleDelay
	}

	start := time.Now()
	deadline := start.Add(readyTimeout)
	var lastErr error
	for {
		c.progress(a.ID, time.Since(start).Seconds()/budget.Seconds())
		info, err := c.inspect(ctx, id)
		if err != nil {
			return fmt.Errorf("inspect new container: %w", err)
		}
		if !info.State.Running {
			return fmt.Errorf("new container exited on startup with code %d, previous version kept", info.State.ExitCode)
		}

		if probeURL == "" {
			startedAt, _ := time.Parse(time.RFC3339Nano, info.State.StartedAt)
			if time.Since(startedAt) >= settleDelay {
				return nil
			}
		} else if lastErr = probeOnce(probeURL); lastErr == nil {
			return nil
		}

		if time.Now().After(deadline) {
			if lastErr != nil {
				return fmt.Errorf("new container never served %s within %s (%w), previous version kept",
					a.HealthPath, readyTimeout, lastErr)
			}
			return fmt.Errorf("new container did not stay up for %s, previous version kept", settleDelay)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func probeOnce(url string) error {
	resp, err := readyClient.Get(url)
	if err != nil {
		return err
	}
	_ = resp.Body.Close() // the status code below is the whole answer
	if resp.StatusCode >= 400 {
		return fmt.Errorf("status %s", resp.Status)
	}
	return nil
}

// syncSource makes apps/<id>/source hold the code to build and returns its
// path: a clone when there is nothing checked out — or when what is checked
// out is another repository or another branch than the app now names — a
// fast-forward to the branch head when pull is set, and otherwise the commit
// already on disk.
//
// The clone URL stays exactly as the operator entered it. Credentials reach
// git through the environment instead (see gitRun), which is what keeps the
// checkout on disk free of secrets and lets a rotated token take effect
// without re-cloning.
func (c *Client) syncSource(ctx context.Context, a *db.App, pull bool) (string, error) {
	src := c.sourceDir(a.ID)
	c.stage(a.ID, phaseFetch)

	if _, err := os.Stat(filepath.Join(src, ".git")); err != nil {
		// No checkout to build from, so this clones whether or not an update
		// was asked for.
		return src, c.cloneSource(ctx, a, src)
	}
	// The app was moved to another repository or branch since this was
	// cloned. Pulling would advance the old one, and a redeploy would rebuild
	// it, so both start again from the new source instead.
	if why := checkoutMismatch(ctx, src, a); why != "" {
		c.note(a.ID, "%s, so it is cloned again", why)
		return src, c.cloneSource(ctx, a, src)
	}
	if !pull {
		c.note(a.ID, "building the commit already checked out")
		return src, nil // rebuild the commit already there
	}
	c.note(a.ID, "pulling %s", a.GitBranch)
	if err := c.gitRun(ctx, func(line string) { c.output(a.ID, line) }, a.GitURL, "-C", src, "pull", "--ff-only"); err != nil {
		return "", err
	}
	c.note(a.ID, "at %s", headCommit(ctx, src))
	c.dropStoredCredential(ctx, src, a.GitURL)
	return src, nil
}

// cloneSource puts a fresh clone of the app's repository at src.
//
// The clone lands beside src first and only replaces it once it has worked. A
// repository that cannot be reached — a typo in a new URL, a branch that does
// not exist, a token that lacks access — then fails the deploy and leaves the
// checkout the running app was built from where it was, which a stack still
// needs in order to be stopped or restarted.
func (c *Client) cloneSource(ctx context.Context, a *db.App, src string) error {
	next := src + ".next"
	// A leftover from a clone that died halfway; nothing in it is worth keeping.
	_ = os.RemoveAll(next)
	args := []string{"clone", "--depth", "1"}
	if a.GitBranch != "" {
		args = append(args, "--branch", a.GitBranch)
	}
	args = append(args, a.GitURL, next)
	c.note(a.ID, "cloning %s (%s)", redactURLs(a.GitURL), a.GitBranch)
	if err := c.gitRun(ctx, func(line string) { c.output(a.ID, line) }, a.GitURL, args...); err != nil {
		_ = os.RemoveAll(next)
		return err
	}
	if err := os.RemoveAll(src); err != nil {
		_ = os.RemoveAll(next)
		return fmt.Errorf("removing the previous checkout: %w", err)
	}
	if err := os.Rename(next, src); err != nil {
		return fmt.Errorf("moving the new checkout into place: %w", err)
	}
	c.note(a.ID, "at %s", headCommit(ctx, src))
	c.dropStoredCredential(ctx, src, a.GitURL)
	return nil
}

// checkoutMismatch says why the checkout at src is not the one the app names,
// or returns "" when it is.
//
// Credentials are left out of the comparison: a checkout cloned by an earlier
// version may still carry a token in its remote, and that alone is no reason
// to clone again — dropStoredCredential deals with it.
func checkoutMismatch(ctx context.Context, src string, a *db.App) string {
	out, err := exec.CommandContext(ctx, "git", "-C", src, "remote", "get-url", "origin").Output()
	if err != nil {
		return "the checkout does not say which repository it came from"
	}
	if withoutCredentials(strings.TrimSpace(string(out))) != withoutCredentials(a.GitURL) {
		return "the checkout is of another repository"
	}
	if a.GitBranch == "" {
		return ""
	}
	out, err = exec.CommandContext(ctx, "git", "-C", src, "rev-parse", "--abbrev-ref", "HEAD").Output()
	if err != nil {
		return "the checkout does not say which branch it is on"
	}
	switch head := strings.TrimSpace(string(out)); {
	case head == a.GitBranch:
		return ""
	case head == "HEAD" && gitHasRef(ctx, src, "refs/tags/"+a.GitBranch):
		// Cloned from a tag, which leaves no branch checked out.
		return ""
	}
	return "the checkout is of another branch"
}

// gitHasRef reports whether a checkout has the given ref.
func gitHasRef(ctx context.Context, src, ref string) bool {
	return exec.CommandContext(ctx, "git", "-C", src, "rev-parse", "-q", "--verify", ref).Run() == nil
}

// dropStoredCredential rewrites a remote that carries credentials back to the
// bare URL.
//
// Nothing here writes such a remote any more, but installs created before this
// have one: earlier versions cloned from a URL with the token embedded, and
// git copied it verbatim into .git/config. That leaves the token inside the
// app's source directory — and inside every backup of it — and pins the
// checkout to that one token, so rotating the credential would change nothing.
func (c *Client) dropStoredCredential(ctx context.Context, src, plainURL string) {
	if !strings.HasPrefix(plainURL, "https://") {
		return
	}
	out, err := exec.CommandContext(ctx, "git", "-C", src, "remote", "get-url", "origin").Output()
	if err != nil || !strings.Contains(strings.TrimSpace(string(out)), "@") {
		return
	}
	// A rewrite that fails leaves the token in .git/config, which is the
	// whole thing this exists to undo — so it is said out loud rather than
	// left to look like it worked.
	if err := exec.CommandContext(ctx, "git", "-C", src, "remote", "set-url", "origin", plainURL).Run(); err != nil {
		log.Printf("git: clearing the stored credential in %s: %v", src, err)
	}
}

// deployGit clones (or updates) the repository and then runs it the way the
// repository itself asks to be run: as a compose stack when it carries a
// compose file, otherwise as one container built from its Dockerfile. See
// GitBuildFor for how that is decided and how an operator overrides it.
//
// pull decides whether the existing checkout is advanced to the branch head
// first. Without it the app is redeployed from the commit already on disk,
// which is what makes a redeploy repeatable: the same code, with whatever
// configuration changed around it.
//
// The returned tag is empty for a stack, which has no single image to name.
func (c *Client) deployGit(ctx context.Context, a *db.App, pull bool) (string, error) {
	src, err := c.syncSource(ctx, a, pull)
	if err != nil {
		return "", err
	}
	return c.deploySource(ctx, a, src, pull, "the repository")
}

// deployLocal builds the folder last uploaded for the app with qsr. pull asks
// a stack to pull the images it names, as an update of a git stack does.
func (c *Client) deployLocal(ctx context.Context, a *db.App, pull bool) (string, error) {
	src := c.sourceDir(a.ID)
	if st, err := os.Stat(src); err != nil || !st.IsDir() {
		return "", fmt.Errorf("nothing has been uploaded yet: deploy a folder with `qsr deploy %s <folder>`", a.Subdomain)
	}
	c.note(a.ID, "building the folder uploaded last")
	return c.deploySource(ctx, a, src, pull, "the uploaded folder")
}

// deploySource builds a source tree on disk — a checkout or an uploaded
// folder, named by what for the error that has neither file to build from —
// as a stack or as a single image, and runs it.
func (c *Client) deploySource(ctx context.Context, a *db.App, src string, pull bool, what string) (string, error) {
	// Switching a source between the two modes moves its containers
	// somewhere else entirely, so whatever the app ran before has to be
	// removed here — nothing further down would recognise it as this app's.
	// Volumes are left alone: a mode switch is not a request to lose data.
	switch c.GitBuildFor(a).Mode {
	case db.GitBuildCompose:
		for _, ct := range c.appContainers(ctx, a.ID) {
			c.removeContainer(ctx, ct.ID)
		}
		if err := c.writeSourceEnv(ctx, src, a); err != nil {
			return "", err
		}
		return "", c.composeUp(ctx, a, pull)

	case db.GitBuildDockerfile:
		for _, ct := range c.composeContainers(ctx, a.ID) {
			c.removeContainer(ctx, ct.ID)
		}
		tag, err := c.buildImage(ctx, a, src)
		if err != nil {
			return "", err
		}
		// The image was just built from the local source, so there is nothing
		// to pull for it either way.
		if err := c.deployImage(ctx, a, tag, false); err != nil {
			return tag, err
		}
		c.pruneBuilds(ctx, a.ID)
		return tag, nil

	default:
		return "", fmt.Errorf("%s has neither a Dockerfile nor a compose file at its root", what)
	}
}

// writeSourceEnv puts the app's environment where a repository's own compose
// file expects to find it: a .env beside the compose file.
//
// Quasar keeps the canonical copy in apps/<id>/.env, outside the checkout, and
// passes it as --env-file — but that only feeds ${VAR} interpolation of the
// compose file itself. What actually puts variables inside a container is the
// service's own `env_file: .env`, and that resolves against the project
// directory, which for a git app is the checkout. Without this the environment
// an operator typed into the dashboard would reach nothing.
//
// A .env the repository tracks is left alone: overwriting it would discard
// something the author committed on purpose, and leave a dirty working tree
// that the next `git pull --ff-only` refuses to advance.
func (c *Client) writeSourceEnv(ctx context.Context, src string, a *db.App) error {
	if gitTracks(ctx, src, ".env") {
		return nil
	}
	return os.WriteFile(filepath.Join(src, ".env"), []byte(a.EnvContent+"\n"), 0o600)
}

// headCommit describes the commit a checkout sits on, for the deploy log. A
// checkout that will not answer is not worth failing a deploy over, so this
// says so and lets the build go ahead.
func headCommit(ctx context.Context, src string) string {
	out, err := exec.CommandContext(ctx, "git", "-C", src, "log", "-1", "--format=%h %s").Output()
	if err != nil {
		return "an unknown commit"
	}
	return strings.TrimSpace(string(out))
}

// gitTracks reports whether a checkout has the given path under version
// control (as opposed to it being absent, or present but untracked).
func gitTracks(ctx context.Context, src, path string) bool {
	cmd := exec.CommandContext(ctx, "git", "-C", src, "ls-files", "--error-unmatch", "--", path)
	return cmd.Run() == nil
}

// buildImage builds a timestamped image from the checkout's Dockerfile, so
// past builds stay available for rollback until pruneBuilds trims them.
func (c *Client) buildImage(ctx context.Context, a *db.App, src string) (string, error) {
	buildCtx, err := archive.TarWithOptions(src, &archive.TarOptions{})
	if err != nil {
		return "", fmt.Errorf("tar build context: %w", err)
	}
	defer buildCtx.Close()

	c.stage(a.ID, phaseBuild)
	tag := fmt.Sprintf("%s:%d", buildTagPrefix(a.ID), time.Now().Unix())
	c.note(a.ID, "building %s from the Dockerfile", tag)
	resp, err := c.api.ImageBuild(ctx, buildCtx, client.ImageBuildOptions{
		Tags:       []string{tag},
		Dockerfile: "Dockerfile",
		Remove:     true,
		// Pinned rather than left to the daemon, because this is what makes the
		// output readable: the classic builder narrates itself in "Step 3/12"
		// lines, which is both what reaches the pane and what moves the bar.
		// BuildKit answers the same request with a binary trace instead.
		Version: build.BuilderV1,
	})
	if err != nil {
		return "", fmt.Errorf("build: %w", err)
	}
	defer resp.Body.Close()
	// The build only actually runs while the response stream is consumed;
	// scan it for an error message as we drain.
	if err := drainBuildOutput(resp.Body, func(line string) { c.output(a.ID, line) },
		func(frac float64) { c.progress(a.ID, frac) }); err != nil {
		return "", err
	}
	return tag, nil
}

// pruneBuilds removes old git-built images beyond the rollback window.
func (c *Client) pruneBuilds(ctx context.Context, appID string) {
	list, err := c.api.ImageList(ctx, client.ImageListOptions{
		Filters: make(client.Filters).Add("reference", buildTagPrefix(appID)+":*"),
	})
	if err != nil || len(list.Items) <= keepBuilds {
		return
	}
	sort.Slice(list.Items, func(i, j int) bool { return list.Items[i].Created > list.Items[j].Created })
	for _, img := range list.Items[keepBuilds:] {
		// Best effort: an image still referenced by a stopped container will
		// not go, and the next prune will find it again.
		if _, err := c.api.ImageRemove(ctx, img.ID, client.ImageRemoveOptions{Force: true, PruneChildren: true}); err != nil {
			log.Printf("prune: removing the old build %s: %v", img.ID[:12], err)
		}
	}
}

// BuildTags lists the app's locally available git-build tags (for rollback).
func (c *Client) BuildTags(ctx context.Context, appID string) []string {
	list, err := c.api.ImageList(ctx, client.ImageListOptions{
		Filters: make(client.Filters).Add("reference", buildTagPrefix(appID)+":*"),
	})
	if err != nil {
		return nil
	}
	var tags []string
	for _, img := range list.Items {
		tags = append(tags, img.RepoTags...)
	}
	sort.Sort(sort.Reverse(sort.StringSlice(tags)))
	return tags
}

// deployCompose writes the compose file the operator pasted into Quasar and
// brings its stack up. A git app skips the writing — its compose file comes
// from the repository — and goes straight to composeUp.
func (c *Client) deployCompose(ctx context.Context, a *db.App, pull bool) error {
	dir := c.AppDir(a.ID)
	if err := os.WriteFile(filepath.Join(dir, "docker-compose.yml"), []byte(a.ComposeYAML), 0o644); err != nil {
		return err
	}
	return c.composeUp(ctx, a, pull)
}

// composeUp brings an app's stack up through the docker compose CLI (installed
// in the dashboard image, pointed at the socket proxy).
//
// `up` only pulls an image it does not already have, so a stack pinned to a
// moving tag would otherwise keep running the copy it was first deployed with,
// forever. pull is what makes it advance.
func (c *Client) composeUp(ctx context.Context, a *db.App, pull bool) error {
	// First, because it decides which file everything below runs with: an
	// ordinary compose file is rewritten here into one that can run behind
	// Traefik.
	if err := c.writeAdaptedCompose(a); err != nil {
		return err
	}
	// Then, for what the rewrite could not settle — a stack whose front end
	// Quasar could not single out still publishes port 80. A collision fails on
	// the very last container compose starts, having spent the whole deploy
	// building images and starting the other services.
	if err := c.checkComposePorts(ctx, a); err != nil {
		return err
	}
	if pull {
		c.stage(a.ID, phaseFetch)
		c.note(a.ID, "pulling the stack's images")
		// --ignore-buildable: a service with a build context has no image to
		// pull, and its absence from the registry is not an error.
		if err := c.compose(ctx, a, "pull", "--ignore-buildable"); err != nil {
			return err
		}
	}
	c.stage(a.ID, phaseBuild)
	c.note(a.ID, "bringing the stack up")
	return c.compose(ctx, a, "up", "-d", "--build", "--remove-orphans")
}

// composeCmd builds a `docker compose` invocation for an app, with its project
// name and files.
func (c *Client) composeCmd(ctx context.Context, a *db.App, args ...string) (*exec.Cmd, error) {
	dir, file := c.composeContext(a)
	if file == "" {
		return nil, fmt.Errorf("this application has no compose file")
	}
	base := []string{"compose", "-p", composeProject(a.ID), "-f", file}
	// The app's env lives where Quasar put it, which for a git app is beside
	// the checkout rather than in it.
	env := filepath.Join(c.AppDir(a.ID), ".env")
	if _, err := os.Stat(env); err == nil {
		base = append(base, "--env-file", env)
	}
	cmd := exec.CommandContext(ctx, "docker", append(base, args...)...)
	cmd.Dir = dir
	return cmd, nil
}

// compose runs `docker compose` for an app, streaming its output into the
// deploy log line by line. A stack build is the longest thing Quasar does and
// the one with the most to say while it does it, so it is watched as it runs
// rather than reported once it is over.
func (c *Client) compose(ctx context.Context, a *db.App, args ...string) error {
	cmd, err := c.composeCmd(ctx, a, args...)
	if err != nil {
		return err
	}
	sink := &lineSink{emit: c.composeWatcher(a.ID), keep: composeErrLines}
	// The same sink for both, which is also what has os/exec give the command a
	// single pipe: interleaved as the operator would see them in a terminal, and
	// with no two goroutines writing to it.
	cmd.Stdout, cmd.Stderr = sink, sink
	err = cmd.Run()
	sink.flush()
	if err != nil {
		return fmt.Errorf("docker compose %s: %s: %w", args[0], sink.text(), err)
	}
	return nil
}

// composeWatcher reads a compose command's output for the two things the
// progress bar can take from it: how far into a build stage it is, and the
// moment it stops building and starts putting containers up.
func (c *Client) composeWatcher(appID string) func(string) {
	return func(line string) {
		c.output(appID, line)
		if composeStarting.MatchString(line) {
			c.stage(appID, phaseStart)
			return
		}
		if frac, ok := buildLineFrac(line); ok {
			c.progress(appID, frac)
		}
	}
}

// composeOutput runs `docker compose` and returns its stdout alone, keeping
// stderr for the error message — compose writes warnings there, which would
// otherwise land in the middle of the JSON a caller is parsing.
func (c *Client) composeOutput(ctx context.Context, a *db.App, args ...string) ([]byte, error) {
	cmd, err := c.composeCmd(ctx, a, args...)
	if err != nil {
		return nil, err
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("docker compose %s: %s: %w", args[0], composeTail(stderr.Bytes()), err)
	}
	return stdout.Bytes(), nil
}

// composeErrLines is how much of a failed compose command's output is quoted
// back to the operator.
const composeErrLines = 20

// composeTail keeps the end of a compose command's output for the error
// message. Building a stack streams hundreds of BuildKit progress lines and
// only says what actually went wrong on the last few, so quoting all of it
// buries the failure — in the status panel, which renders it as one block, and
// in the deployments table, which stores it.
func composeTail(out []byte) string {
	var kept []string
	for _, line := range strings.Split(string(out), "\n") {
		if line = strings.TrimRight(line, " \t\r"); line != "" {
			kept = append(kept, line)
		}
	}
	if len(kept) > composeErrLines {
		omitted := fmt.Sprintf("[%d earlier lines omitted]", len(kept)-composeErrLines)
		kept = append([]string{omitted}, kept[len(kept)-composeErrLines:]...)
	}
	return strings.Join(kept, "\n")
}

// envLines splits .env-style content into KEY=VALUE strings for the container.
func envLines(content string) []string {
	var env []string
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || !strings.Contains(line, "=") {
			continue
		}
		env = append(env, line)
	}
	return env
}
