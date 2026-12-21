package writers_test

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/syntasso/kratix/api/v1alpha1"
	"github.com/syntasso/kratix/lib/writers"
	"github.com/syntasso/kratix/util/git"
)

var _ = Describe("NewGitWriter", func() {
	var (
		logger         logr.Logger
		dest           v1alpha1.Destination
		stateStoreSpec v1alpha1.GitStateStoreSpec
	)

	BeforeEach(func() {
		logger = ctrl.Log.WithName("setup")
		stateStoreSpec = v1alpha1.GitStateStoreSpec{
			StateStoreCoreFields: v1alpha1.StateStoreCoreFields{
				Path: "state-store-path",
				SecretRef: &corev1.SecretReference{
					Namespace: "default",
					Name:      "dummy-secret",
				},
			},
			AuthMethod: "basicAuth",
			URL:        "https://github.com/syntasso/kratix",
			Branch:     "test",
			GitAuthor: v1alpha1.GitAuthor{
				Email: "test@example.com",
				Name:  "a-user",
			},
		}

		dest = v1alpha1.Destination{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "default",
				Name:      "test",
			},
			Spec: v1alpha1.DestinationSpec{
				Path: "dst-path/",
			},
		}

	})

	It("returns a valid GitWriter", func() {
		creds := map[string][]byte{
			"username": []byte("user1"),
			"password": []byte("pw1"),
		}
		stateStoreSpec.GitAuthor = v1alpha1.GitAuthor{
			Email: "test@example.com",
			Name:  "a-user",
		}
		writer, err := writers.NewGitWriter(logger, stateStoreSpec, dest.Spec.Path, creds)
		Expect(err).NotTo(HaveOccurred())
		Expect(writer).To(BeAssignableToTypeOf(&writers.GitWriter{}))
		gitWriter, ok := writer.(*writers.GitWriter)
		Expect(ok).To(BeTrue())
		Expect(gitWriter.GitServer.URL).To(Equal("https://github.com/syntasso/kratix"))
		Expect(gitWriter.GitServer.Branch).To(Equal("test"))
		Expect(gitWriter.Author.Email).To(Equal("test@example.com"))
		Expect(gitWriter.Author.Name).To(Equal("a-user"))
		Expect(gitWriter.Path).To(Equal("state-store-path/dst-path"))
	})

	It("removes leading slash from the Path", func() {
		creds := map[string][]byte{
			"username": []byte("user1"),
			"password": []byte("pw1"),
		}
		By("removing the leading slash when StateStore.Path is defined", func() {
			stateStoreSpec.Path = "/test"
			writer, err := writers.NewGitWriter(logger, stateStoreSpec, dest.Spec.Path, creds)
			Expect(err).NotTo(HaveOccurred())
			Expect(writer).To(BeAssignableToTypeOf(&writers.GitWriter{}))
			gitWriter, ok := writer.(*writers.GitWriter)
			Expect(ok).To(BeTrue())
			Expect(gitWriter.Path).To(HavePrefix("test"))

			stateStoreSpec.Path = ""
		})

		By("removing the leading slash when Destination.Path is defined", func() {
			dest.Spec.Path = "/dst-test"
			writer, err := writers.NewGitWriter(logger, stateStoreSpec, dest.Spec.Path, creds)
			Expect(err).NotTo(HaveOccurred())
			Expect(writer).To(BeAssignableToTypeOf(&writers.GitWriter{}))
			gitWriter, ok := writer.(*writers.GitWriter)
			Expect(ok).To(BeTrue())
			Expect(gitWriter.Path).To(HavePrefix("dst-test"))
		})
	})

	Context("authenticate with SSH", func() {
		It("returns a valid GitWriter", func() {
			stateStoreSpec.AuthMethod = "ssh"
			stateStoreSpec.URL = "test-user@test.ghe.com:test-org/test-state-store.git"
			key, err := rsa.GenerateKey(rand.Reader, 1024)
			Expect(err).NotTo(HaveOccurred())

			writer, err := writers.NewGitWriter(logger, stateStoreSpec, dest.Spec.Path, generateSSHCreds(key))
			Expect(err).NotTo(HaveOccurred())
			Expect(writer).To(BeAssignableToTypeOf(&writers.GitWriter{}))
			gitWriter, ok := writer.(*writers.GitWriter)
			Expect(ok).To(BeTrue())
			Expect(gitWriter.GitServer.URL).To(Equal("test-user@test.ghe.com:test-org/test-state-store.git"))
			Expect(gitWriter.GitServer.Branch).To(Equal("test"))
			Expect(gitWriter.Author.Email).To(Equal("test@example.com"))
			Expect(gitWriter.Author.Name).To(Equal("a-user"))
		})

		It("set ssh user according to the state store url", func() {
			stateStoreSpec.URL = "test-user@test.ghe.com:test-org/test-state-store.git"
			stateStoreSpec.AuthMethod = "ssh"
			key, err := rsa.GenerateKey(rand.Reader, 1024)
			Expect(err).NotTo(HaveOccurred())

			writer, err := writers.NewGitWriter(logger, stateStoreSpec, dest.Spec.Path, generateSSHCreds(key))
			Expect(err).NotTo(HaveOccurred())
			Expect(writer).To(BeAssignableToTypeOf(&writers.GitWriter{}))
			gitWriter, ok := writer.(*writers.GitWriter)
			Expect(ok).To(BeTrue())
			Expect(gitWriter.GitServer.URL).To(Equal("test-user@test.ghe.com:test-org/test-state-store.git"))
		})
	})

	Context("authenticate with GitHub App", func() {
		var (
			jwtCalled, tokenCalled         bool
			tokenAPIURL                    string
			creds                          map[string][]byte
			origGenerateGitHubAppJWT       func(string, string) (string, error)
			origGetGitHubInstallationToken func(string, string, string, bool) (string, error)
		)
		BeforeEach(func() {
			jwtCalled = false
			tokenCalled = false
			tokenAPIURL = ""
			origGenerateGitHubAppJWT = git.GenerateGitHubAppJWT
			origGetGitHubInstallationToken = git.GetGitHubInstallationToken
			git.GenerateGitHubAppJWT = func(appID, pk string) (string, error) {
				jwtCalled = true
				return "jwt", nil
			}
			git.GetGitHubInstallationToken = func(apiURL, installationID, jwt string, insecure bool) (string, error) {
				tokenCalled = true
				tokenAPIURL = apiURL
				return "token", nil
			}
			stateStoreSpec.AuthMethod = "githubApp"
			creds = map[string][]byte{
				"appID":          []byte("123"),
				"installationID": []byte("456"),
				"privateKey":     []byte("dummy"),
			}
		})
		AfterEach(func() {
			git.GenerateGitHubAppJWT = origGenerateGitHubAppJWT
			git.GetGitHubInstallationToken = origGetGitHubInstallationToken
		})
		It("returns a valid GitWriter", func() {
			writer, err := writers.NewGitWriter(logger, stateStoreSpec, dest.Spec.Path, creds)
			Expect(err).NotTo(HaveOccurred())
			Expect(writer).To(BeAssignableToTypeOf(&writers.GitWriter{}))
			Expect(jwtCalled).To(BeTrue())
			Expect(tokenCalled).To(BeTrue())
		})

		It("talks to github.com by default", func() {
			_, err := writers.NewGitWriter(logger, stateStoreSpec, dest.Spec.Path, creds)
			Expect(err).NotTo(HaveOccurred())
			Expect(tokenAPIURL).To(Equal("https://api.github.com"))
		})

		It("talks to the GitHub API URL given by the option", func() {
			_, err := writers.NewGitWriter(logger, stateStoreSpec, dest.Spec.Path, creds,
				writers.WithGitHubAPIURL("https://github.example.com/api/v3/"))
			Expect(err).NotTo(HaveOccurred())
			Expect(tokenAPIURL).To(Equal("https://github.example.com/api/v3"))
		})
	})

	Describe("UpdateFiles", func() {
		var (
			runner    *fakeGitExecutor
			creds     map[string][]byte
			workloads []v1alpha1.Workload
		)

		BeforeEach(func() {
			runner = &fakeGitExecutor{root: GinkgoT().TempDir()}
			creds = map[string][]byte{
				"username": []byte("user1"),
				"password": []byte("pw1"),
			}
			workloads = []v1alpha1.Workload{{Filepath: "deployment.yaml", Content: "kind: Deployment"}}
		})

		It("pushes to the state store branch", func() {
			writer, err := writers.NewGitWriter(logger, stateStoreSpec, dest.Spec.Path, creds)
			Expect(err).NotTo(HaveOccurred())
			gitWriter := writer.(*writers.GitWriter)
			gitWriter.Runner = runner

			sha, err := gitWriter.UpdateFiles("", "my-workplacement", workloads, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(sha).To(Equal("sha"))
			Expect(runner.committed).To(Equal("Update from: my-workplacement"))
			Expect(runner.pushedTo).To(Equal("test"))
		})

		It("never force-pushes", func() {
			writer, err := writers.NewGitWriter(logger, stateStoreSpec, dest.Spec.Path, creds)
			Expect(err).NotTo(HaveOccurred())
			gitWriter := writer.(*writers.GitWriter)
			gitWriter.Runner = runner

			_, err = gitWriter.UpdateFiles("", "my-workplacement", workloads, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(runner.forced).To(BeFalse())
		})
	})

	Describe("ValidatePermissions", func() {
		var (
			gitWriter *writers.GitWriter
			creds     map[string][]byte
		)

		BeforeEach(func() {
			creds = map[string][]byte{
				"username": []byte("user1"),
				"password": []byte("pw1"),
			}

			var err error
			writer, err := writers.NewGitWriter(logger, stateStoreSpec, dest.Spec.Path, creds)
			Expect(err).NotTo(HaveOccurred())
			var ok bool
			gitWriter, ok = writer.(*writers.GitWriter)
			Expect(ok).To(BeTrue())
		})

		It("returns an error when authentication fails", func() {
			invalidCreds := map[string][]byte{
				"username": []byte("invalid"),
				"password": []byte("invalid"),
			}
			writer, err := writers.NewGitWriter(logger, stateStoreSpec, dest.Spec.Path, invalidCreds)
			Expect(err).NotTo(HaveOccurred())
			var ok bool
			gitWriter, ok = writer.(*writers.GitWriter)
			Expect(ok).To(BeTrue())

			err = gitWriter.ValidatePermissions()
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(Or(
				ContainSubstring("failed to set up local directory with repo"),
				ContainSubstring("authentication"),
				ContainSubstring("permission"),
				ContainSubstring("authorization"),
			))
		})
	})

	Describe("generateGitHubAppJWT", func() {
		It("returns a signed JWT with valid RSA key and appID", func() {
			pemStr := generatePEMFromPKCS1RSAKey()
			jwt, err := git.GenerateGitHubAppJWT("12345", pemStr)
			Expect(err).NotTo(HaveOccurred())
			Expect(jwt).NotTo(BeEmpty())
		})

		It("parses RSA private key in PKCS#8 format", func() {
			pemStr := generatePEMFromPKCS8RSAKey()
			jwt, err := git.GenerateGitHubAppJWT("12345", pemStr)
			Expect(err).NotTo(HaveOccurred())
			Expect(jwt).NotTo(BeEmpty())
		})

		It("returns error for invalid PEM", func() {
			jwt, err := git.GenerateGitHubAppJWT("12345", "not-a-pem")
			Expect(err).To(HaveOccurred())
			Expect(jwt).To(BeEmpty())
		})

		It("returns error for non-RSA PEM", func() {
			block := pem.Block{Type: "EC PRIVATE KEY", Bytes: []byte("bad")}
			pemBytes := pem.EncodeToMemory(&block)
			jwt, err := git.GenerateGitHubAppJWT("12345", string(pemBytes))
			Expect(err).To(HaveOccurred())
			Expect(jwt).To(BeEmpty())
		})

		It("returns error for non-RSA PKCS#8 key", func() {
			pemStr := generatePEMFromPKCS8ECKey()
			jwt, err := git.GenerateGitHubAppJWT("12345", pemStr)
			Expect(err).To(HaveOccurred())
			Expect(jwt).To(BeEmpty())
		})
	})

	Describe("getGitHubInstallationToken", func() {
		var server *httptest.Server

		AfterEach(func() {
			if server != nil {
				server.Close()
			}
		})

		It("returns token on 201 response", func() {
			server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				Expect(r.Method).To(Equal(http.MethodPost))
				Expect(r.Header.Get("Authorization")).To(Equal("Bearer jwt"))
				Expect(r.Header.Get("Accept")).To(Equal("application/vnd.github+json"))

				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(map[string]string{"token": "abc123"})
			}))

			tok, err := git.GetGitHubInstallationToken(server.URL, "123", "jwt", false)
			Expect(err).NotTo(HaveOccurred())
			Expect(tok).To(Equal("abc123"))
		})

		It("returns error on non-201 response", func() {
			server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]string{"message": "bad creds"})
			}))

			tok, err := git.GetGitHubInstallationToken(server.URL, "123", "jwt", false)
			Expect(err).To(HaveOccurred())
			Expect(tok).To(BeEmpty())
			Expect(err.Error()).To(ContainSubstring("bad creds"))
		})

		It("returns error if token is empty", func() {
			server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(map[string]string{"token": ""})
			}))

			tok, err := git.GetGitHubInstallationToken(server.URL, "123", "jwt", false)
			Expect(err).To(HaveOccurred())
			Expect(tok).To(BeEmpty())
		})
	})
})

var _ = Describe("WriteFiles", func() {
	var (
		logger logr.Logger
		runner *fakeGitExecutor
		dir    string
	)

	BeforeEach(func() {
		logger = ctrl.Log.WithName("stage")
		runner = &fakeGitExecutor{root: GinkgoT().TempDir()}
		dir = filepath.Join(runner.root, "dest", "resources")
	})

	It("writes each workload under the directory and stages it", func() {
		workloads := []v1alpha1.Workload{
			{Filepath: "deployment.yaml", Content: "kind: Deployment"},
			{Filepath: "nested/service.yaml", Content: "kind: Service"},
		}

		Expect(writers.WriteFiles(runner, dir, workloads, logger)).To(Succeed())

		Expect(os.ReadFile(filepath.Join(dir, "deployment.yaml"))).To(Equal([]byte("kind: Deployment")))
		Expect(os.ReadFile(filepath.Join(dir, "nested", "service.yaml"))).To(Equal([]byte("kind: Service")))
		Expect(runner.added).To(ConsistOf(
			filepath.Join(dir, "deployment.yaml"),
			filepath.Join(dir, "nested", "service.yaml"),
		))
	})

	It("stages nothing when there are no workloads", func() {
		Expect(writers.WriteFiles(runner, dir, nil, logger)).To(Succeed())
		Expect(runner.added).To(BeEmpty())
	})

	It("refuses a workload whose path escapes the clone", func() {
		workloads := []v1alpha1.Workload{
			{Filepath: "../../../../escaped.yaml", Content: "kind: Secret"},
		}

		err := writers.WriteFiles(runner, dir, workloads, logger)
		Expect(err).To(MatchError(writers.ErrPathOutsideRepository))
		Expect(runner.added).To(BeEmpty())
	})

	It("refuses a workload that escapes its destination dir but stays inside the clone", func() {
		workloads := []v1alpha1.Workload{
			{Filepath: "../../sibling-dest/resources/file.yaml", Content: "kind: ConfigMap"},
		}

		err := writers.WriteFiles(runner, dir, workloads, logger)
		Expect(err).To(MatchError(writers.ErrPathOutsideRepository))
		Expect(runner.added).To(BeEmpty())
		Expect(filepath.Join(runner.root, "sibling-dest", "resources", "file.yaml")).NotTo(BeAnExistingFile())
	})

	It("refuses a workload targeting a sibling that shares the directory-name prefix", func() {
		workloads := []v1alpha1.Workload{
			{Filepath: "../resources-sibling/other.yaml", Content: "kind: ConfigMap"},
		}

		err := writers.WriteFiles(runner, dir, workloads, logger)
		Expect(err).To(MatchError(writers.ErrPathOutsideRepository))
		Expect(runner.added).To(BeEmpty())
		Expect(filepath.Join(runner.root, "dest", "resources-sibling", "other.yaml")).NotTo(BeAnExistingFile())
	})

	It("allows a contained filename that merely contains ..", func() {
		workloads := []v1alpha1.Workload{
			{Filepath: "weird..name.yaml", Content: "kind: ConfigMap"},
		}

		Expect(writers.WriteFiles(runner, dir, workloads, logger)).To(Succeed())
		Expect(os.ReadFile(filepath.Join(dir, "weird..name.yaml"))).To(Equal([]byte("kind: ConfigMap")))
		Expect(runner.added).To(ConsistOf(filepath.Join(dir, "weird..name.yaml")))
	})
})

// fakeGitExecutor records what the writer asks the git runner to do.
type fakeGitExecutor struct {
	root      string
	added     []string
	committed string
	pushedTo  string
	forced    bool
}

func (f *fakeGitExecutor) Add(files ...string) (string, error) {
	f.added = append(f.added, files...)
	return "", nil
}
func (f *fakeGitExecutor) Clone(branch string) (string, error) { return f.root, nil }
func (f *fakeGitExecutor) Commit(message, author, email string) (string, error) {
	f.committed = message
	return "sha", nil
}
func (f *fakeGitExecutor) Push(branch string, force bool) (string, error) {
	f.pushedTo = branch
	f.forced = force
	return "", nil
}
func (f *fakeGitExecutor) Root() string                      { return f.root }
func (f *fakeGitExecutor) HasChanges() (bool, error)         { return true, nil }
func (f *fakeGitExecutor) ResetToRemote(branch string) error { return nil }
func (f *fakeGitExecutor) RemoveDirectory(dir string) error  { return nil }
func (f *fakeGitExecutor) RemoveFile(file string) error      { return nil }

func generateSSHCreds(key *rsa.PrivateKey) map[string][]byte {
	privateKeyPEM := pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	}
	var b bytes.Buffer
	if err := pem.Encode(&b, &privateKeyPEM); err != nil {
		log.Fatalf("Failed to write private key to buffer: %v", err)
	}

	return map[string][]byte{
		"sshPrivateKey": b.Bytes(),
		"knownHosts":    []byte("github.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl"),
	}
}

func generatePEMFromPKCS1RSAKey() string {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	privDER := x509.MarshalPKCS1PrivateKey(key)
	block := pem.Block{Type: "RSA PRIVATE KEY", Bytes: privDER}
	return string(pem.EncodeToMemory(&block))
}

func generatePEMFromPKCS8RSAKey() string {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	privDER, _ := x509.MarshalPKCS8PrivateKey(key)
	block := pem.Block{Type: "PRIVATE KEY", Bytes: privDER}
	return string(pem.EncodeToMemory(&block))
}

func generatePEMFromPKCS8ECKey() string {
	ecKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	privDER, _ := x509.MarshalPKCS8PrivateKey(ecKey)
	block := pem.Block{Type: "PRIVATE KEY", Bytes: privDER}
	return string(pem.EncodeToMemory(&block))
}
