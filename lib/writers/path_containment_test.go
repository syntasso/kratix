package writers_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/lib/writers"
)

// These specs check that the writers keep both the files they write and the files
// they delete within the writer's own directory.
var _ = Describe("Writer path containment", func() {
	Describe("S3Writer", func() {
		var (
			mu      sync.Mutex
			deleted []string
			writer  writers.StateStoreWriter
		)

		BeforeEach(func() {
			deleted = nil
			// Every object is reported to exist; each DELETE is recorded by key.
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
				switch {
				case r.URL.Query().Has("location"):
					fmt.Fprint(w, `<LocationConstraint xmlns="http://s3.amazonaws.com/doc/2006-03-01/">us-east-1</LocationConstraint>`)
				case r.Method == http.MethodDelete:
					mu.Lock()
					deleted = append(deleted, key)
					mu.Unlock()
					w.WriteHeader(http.StatusNoContent)
				default:
					w.Header().Set("ETag", `"etag"`)
					w.Header().Set("Last-Modified", "Thu, 01 Jan 1970 00:00:00 GMT")
				}
			}))
			DeferCleanup(server.Close)
			var err error
			writer, err = writers.NewS3Writer(ctrl.Log, v1alpha1.BucketStateStoreSpec{
				StateStoreCoreFields: v1alpha1.StateStoreCoreFields{Path: "state-store/destination"},
				Endpoint:             strings.TrimPrefix(server.URL, "http://"),
				Insecure:             true,
				BucketName:           "bucket",
			}, "", map[string][]byte{"accessKeyID": []byte("a"), "secretAccessKey": []byte("s")})
			Expect(err).NotTo(HaveOccurred())
		})

		It("deletes a file within the directory", func() {
			_, err := writer.UpdateFiles("", "wp", nil, []string{"file.yaml"})
			Expect(err).NotTo(HaveOccurred())
			Expect(deleted).To(ConsistOf("state-store/destination/file.yaml"))
		})

		DescribeTable("does not delete a path outside the directory",
			func(path string) {
				_, err := writer.UpdateFiles("", "wp", nil, []string{path})
				Expect(err).NotTo(HaveOccurred())
				Expect(deleted).To(BeEmpty())
			},
			Entry("parent directory", "../sibling/file.yaml"),
			Entry("sibling sharing the directory-name prefix", "../destination-2/file.yaml"),
			Entry("state store root", "../../file.yaml"),
			Entry("dot-dot in the middle", "a/../../sibling/file.yaml"),
		)

		It("rejects writing a file outside the directory", func() {
			_, err := writer.UpdateFiles("", "wp", []v1alpha1.Workload{{Filepath: "../sibling/file.yaml"}}, nil)
			Expect(err).To(MatchError(writers.ErrPathOutsideDestination))
		})

		It("resolves an absolute path within the directory", func() {
			_, err := writer.UpdateFiles("", "wp", nil, []string{"/etc/config.yaml"})
			Expect(err).NotTo(HaveOccurred())
			Expect(deleted).To(ConsistOf("state-store/destination/etc/config.yaml"))
		})
	})

	Describe("GitWriter", func() {
		var (
			writer writers.StateStoreWriter
			root   string
		)

		git := func(dir string, args ...string) {
			GinkgoHelper()
			cmd := exec.Command("git", args...)
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
				"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
			out, err := cmd.CombinedOutput()
			Expect(err).NotTo(HaveOccurred(), string(out))
		}

		BeforeEach(func() {
			base := GinkgoT().TempDir()
			bare, seed := filepath.Join(base, "remote.git"), filepath.Join(base, "seed")
			git(base, "init", "--bare", "--initial-branch=main", bare)
			git(base, "init", "--initial-branch=main", seed)
			for _, name := range []string{"destination/file.yaml", "sibling/file.yaml"} {
				Expect(os.MkdirAll(filepath.Dir(filepath.Join(seed, name)), 0o755)).To(Succeed())
				Expect(os.WriteFile(filepath.Join(seed, name), []byte("x"), 0o644)).To(Succeed())
			}
			git(seed, "add", ".")
			git(seed, "commit", "-m", "seed")
			git(seed, "push", "file://"+bare, "main")

			config := filepath.Join(base, "gitconfig")
			Expect(os.WriteFile(config, fmt.Appendf(nil, "[url \"file://%s\"]\n\tinsteadOf = https://example.test/x.git\n", bare), 0o644)).To(Succeed())
			GinkgoT().Setenv("GIT_CONFIG_GLOBAL", config)

			var err error
			writer, err = writers.NewGitWriter(ctrl.Log, v1alpha1.GitStateStoreSpec{
				StateStoreCoreFields: v1alpha1.StateStoreCoreFields{Path: "destination", SecretRef: &corev1.SecretReference{Name: "s", Namespace: "d"}},
				URL:                  "https://example.test/x.git", Branch: "main", AuthMethod: v1alpha1.BasicAuthMethod,
				GitAuthor: v1alpha1.GitAuthor{Name: "t", Email: "t@example.com"},
			}, "", map[string][]byte{"username": []byte("u"), "password": []byte("p")})
			Expect(err).NotTo(HaveOccurred())
			root, err = writer.Init("main")
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(os.RemoveAll, root)
		})

		It("deletes a file within the directory", func() {
			_, err := writer.UpdateFiles("", "wp", nil, []string{"file.yaml"})
			Expect(err).NotTo(HaveOccurred())
			Expect(filepath.Join(root, "destination/file.yaml")).NotTo(BeAnExistingFile())
		})

		It("does not delete a file in a sibling directory", func() {
			_, err := writer.UpdateFiles("", "wp", nil, []string{"../sibling/file.yaml"})
			Expect(err).NotTo(HaveOccurred())
			Expect(filepath.Join(root, "sibling/file.yaml")).To(BeAnExistingFile())
		})

		It("rejects writing a file outside the directory", func() {
			_, err := writer.UpdateFiles("", "wp", []v1alpha1.Workload{{Filepath: "../sibling/new.yaml"}}, nil)
			Expect(err).To(MatchError(writers.ErrPathOutsideRepository))
			Expect(filepath.Join(root, "sibling/new.yaml")).NotTo(BeAnExistingFile())
		})

		It("rejects writing a file within the repository's .git directory", func() {
			before, err := os.ReadFile(filepath.Join(root, ".git/config"))
			Expect(err).NotTo(HaveOccurred())

			_, err = writer.UpdateFiles("", "wp", []v1alpha1.Workload{{Filepath: ".git/config", Content: "changed"}}, nil)
			Expect(err).To(MatchError(writers.ErrPathOutsideRepository))

			after, err := os.ReadFile(filepath.Join(root, ".git/config"))
			Expect(err).NotTo(HaveOccurred())
			Expect(string(after)).To(Equal(string(before)))
		})
	})

	Describe("HasGitSegment", func() {
		DescribeTable("reports whether a path has a .git segment",
			func(path string, expected bool) {
				Expect(writers.HasGitSegment(path)).To(Equal(expected))
			},
			Entry("plain file", "a/b/c.yaml", false),
			Entry("leading .git", ".git/config", true),
			Entry("nested .git", "a/.git/hooks/pre-commit", true),
			Entry("a dotfile that is not .git", ".gitignore", false),
		)
	})
})
