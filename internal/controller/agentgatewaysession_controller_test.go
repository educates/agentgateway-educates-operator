package controller

import (
	"context"
	"encoding/json"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crconfig "sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	agentgatewayv1alpha1 "github.com/educates/agentgateway-educates-operator/api/agentgateway/v1alpha1"
	"github.com/educates/agentgateway-educates-operator/internal/participantkey"
)

var _ = Describe("AgentGatewaySession reconciler", func() {
	var (
		mgrCancel context.CancelFunc
		mgrDone   chan error
	)

	// A short finalizer window so the give-up path can be exercised without the
	// suite waiting two minutes for it.
	const testFinalizerTimeout = 3 * time.Second

	BeforeEach(func() {
		ensureNamespaceExists(testGatewayNamespace)
		ensureNamespaceExists(workshopNamespace)

		// The session reconciler gates on a ready platform and catalog, so both
		// are faked into a ready state rather than driven through a real
		// install: that path is covered by the platform specs.
		createReadyPlatform()
		createReadyCatalog()

		var mgrCtx context.Context
		mgrCtx, mgrCancel = context.WithCancel(ctx)

		mgr, err := ctrl.NewManager(cfg, ctrl.Options{
			Scheme:     k8sClient.Scheme(),
			Metrics:    metricsserver.Options{BindAddress: "0"},
			Controller: crconfig.Controller{SkipNameValidation: ptrTo(true)},
		})
		Expect(err).NotTo(HaveOccurred())

		Expect((&AgentGatewaySessionReconciler{
			Client:           mgr.GetClient(),
			Scheme:           mgr.GetScheme(),
			FinalizerTimeout: testFinalizerTimeout,
		}).SetupWithManager(mgr)).To(Succeed())

		mgrDone = make(chan error, 1)
		go func() {
			defer GinkgoRecover()
			mgrDone <- mgr.Start(mgrCtx)
		}()
	})

	AfterEach(func() {
		mgrCancel()
		Eventually(mgrDone, 10*time.Second).Should(Receive())
		cleanupSessions()
	})

	Describe("minting a key", func() {
		It("writes the plaintext to the workshop namespace and only the hash to the gateway namespace", func() {
			session := createSession("ws-001")

			Eventually(func() metav1.ConditionStatus {
				return sessionCondition(session, agentgatewayv1alpha1.ConditionReady)
			}, pollTimeout, pollInterval).Should(Equal(metav1.ConditionTrue))

			// The Secret must be in the workshop namespace: the attendee's pod
			// runs there and can only resolve a secretKeyRef in its own
			// namespace.
			secret := &corev1.Secret{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: workshopNamespace, Name: "ws-001-agentgateway",
			}, secret)).To(Succeed())

			key := string(secret.Data[agentgatewayv1alpha1.SecretKeyAPIKey])
			Expect(key).NotTo(BeEmpty())
			Expect(participantkey.IsParticipantKey(key)).To(BeTrue(),
				"the Secret must hold a key this operator generated")
			// With the API path: it is what an OpenAI client takes as its base
			// URL, and without it every completion is a 404.
			Expect(string(secret.Data[agentgatewayv1alpha1.SecretKeyBaseURL])).
				To(Equal(testGatewayURL + "/v1"))

			// The registration must be in the gateway namespace: agentgateway
			// resolves API-key credentials only within its own namespace.
			cm := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: testGatewayNamespace, Name: "ws-001-agentgateway",
			}, cm)).To(Succeed())

			// It must carry the hash of the exact key in the Secret, and no key
			// material at all.
			entry := parseRegistrationEntry(cm, "ws-001")
			Expect(entry.KeyHash).To(Equal(participantkey.Hash(key)))
			Expect(entry.KeyHash).To(HavePrefix("sha256:"))
			Expect(entry.Metadata).To(HaveKeyWithValue("session", "ws-001"))

			raw := cm.Data["ws-001"]
			Expect(raw).NotTo(ContainSubstring(key),
				"the registration must never contain key material")
		})

		It("labels the registration so the policy selects it", func() {
			session := createSession("ws-002")

			Eventually(func() metav1.ConditionStatus {
				return sessionCondition(session, agentgatewayv1alpha1.ConditionReady)
			}, pollTimeout, pollInterval).Should(Equal(metav1.ConditionTrue))

			cm := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: testGatewayNamespace, Name: "ws-002-agentgateway",
			}, cm)).To(Succeed())

			// The single API-key policy selects on exactly this label.
			Expect(cm.Labels).To(HaveKeyWithValue(agentgatewayv1alpha1.RegistrationLabel, "true"))
			// And these make a leaked registration findable.
			Expect(cm.Labels).To(HaveKeyWithValue(agentgatewayv1alpha1.SessionLabel, "ws-002"))
			Expect(cm.Labels).To(HaveKeyWithValue(agentgatewayv1alpha1.SessionNSLabel, workshopNamespace))
		})

		It("gives each session its own registration, so concurrent starts do not contend", func() {
			// Thirty attendees starting at once would contend on one shared
			// object, and duplicate keys across ConfigMaps are documented
			// upstream as undefined.
			for _, name := range []string{"ws-c1", "ws-c2", "ws-c3"} {
				createSession(name)
			}

			for _, name := range []string{"ws-c1", "ws-c2", "ws-c3"} {
				Eventually(func() error {
					return k8sClient.Get(ctx, types.NamespacedName{
						Namespace: testGatewayNamespace, Name: name + "-agentgateway",
					}, &corev1.ConfigMap{})
				}, pollTimeout, pollInterval).Should(Succeed())
			}

			// Distinct keys, so one attendee cannot spend another's budget.
			keys := map[string]bool{}
			for _, name := range []string{"ws-c1", "ws-c2", "ws-c3"} {
				secret := &corev1.Secret{}
				Expect(k8sClient.Get(ctx, types.NamespacedName{
					Namespace: workshopNamespace, Name: name + "-agentgateway",
				}, secret)).To(Succeed())
				key := string(secret.Data[agentgatewayv1alpha1.SecretKeyAPIKey])
				Expect(keys[key]).To(BeFalse(), "two sessions were given the same key")
				keys[key] = true
			}
		})
	})

	Describe("ownership", func() {
		// An object in the workshop namespace but owned by the session
		// namespace is both reachable by the attendee's pod and collected on
		// teardown. Educates relies on this for its own session Secrets
		// (ADR-0002), which is what makes it platform-idiomatic here.
		It("owns the Secret by the session namespace, and the registration by nothing", func() {
			sessionNS := ensureSessionNamespace("ws-003")
			session := createSession("ws-003")

			Eventually(func() metav1.ConditionStatus {
				return sessionCondition(session, agentgatewayv1alpha1.ConditionReady)
			}, pollTimeout, pollInterval).Should(Equal(metav1.ConditionTrue))

			secret := &corev1.Secret{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: workshopNamespace, Name: "ws-003-agentgateway",
			}, secret)).To(Succeed())

			Expect(secret.OwnerReferences).To(HaveLen(1))
			Expect(secret.OwnerReferences[0].Kind).To(Equal("Namespace"))
			Expect(secret.OwnerReferences[0].Name).To(Equal("ws-003"))
			Expect(secret.OwnerReferences[0].UID).To(Equal(sessionNS.UID))

			// The registration is in a namespace that outlives every session,
			// so nothing owns it, which is precisely why it needs a finalizer.
			cm := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: testGatewayNamespace, Name: "ws-003-agentgateway",
			}, cm)).To(Succeed())
			Expect(cm.OwnerReferences).To(BeEmpty(),
				"the registration must not be owned, or it would be collected before cleanup could run")

			// The grant records which namespace took ownership. That record is
			// what lets a later repair tell a session ending from an
			// accidental deletion: by then the namespace is usually gone, and
			// the owner reference with it.
			Eventually(func() string {
				got := &agentgatewayv1alpha1.AgentGatewaySession{}
				if err := k8sClient.Get(ctx, types.NamespacedName{
					Namespace: workshopNamespace, Name: "ws-003",
				}, got); err != nil {
					return ""
				}
				return got.Status.SessionNamespace
			}, pollTimeout, pollInterval).Should(Equal("ws-003"),
				"the owning session namespace must be recorded on status")
		})
	})

	Describe("idempotency", func() {
		// The regression test for the create-only defect inherited from the
		// prior art, in reverse: generating a key on every pass would rotate a
		// live attendee out of their session mid-workshop.
		It("does not rotate the key on a second reconcile", func() {
			session := createSession("ws-004")

			Eventually(func() metav1.ConditionStatus {
				return sessionCondition(session, agentgatewayv1alpha1.ConditionReady)
			}, pollTimeout, pollInterval).Should(Equal(metav1.ConditionTrue))

			firstKey := readKey("ws-004")
			Expect(firstKey).NotTo(BeEmpty())

			cm := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: testGatewayNamespace, Name: "ws-004-agentgateway",
			}, cm)).To(Succeed())
			firstResourceVersion := cm.ResourceVersion

			// Force another reconcile by bumping the spec.
			edited := updateObject(session, func(live *agentgatewayv1alpha1.AgentGatewaySession) {
				live.Spec.TokenBudget = agentgatewayv1alpha1.TokenBudgetValue(200000)
			})

			Eventually(func() int64 {
				got := &agentgatewayv1alpha1.AgentGatewaySession{}
				if err := k8sClient.Get(ctx, types.NamespacedName{
					Namespace: workshopNamespace, Name: "ws-004",
				}, got); err != nil {
					return 0
				}
				return got.Status.ObservedGeneration
			}, pollTimeout, pollInterval).Should(Equal(edited.Generation))

			Expect(readKey("ws-004")).To(Equal(firstKey),
				"a reconcile must never rotate a live attendee's key")

			// The registration follows the edited budget. Rewriting it is
			// required here, and must still not rotate the key: the hash the
			// attendee holds is unchanged even though the entry was rewritten.
			Eventually(func() string {
				live := &corev1.ConfigMap{}
				if err := k8sClient.Get(ctx, types.NamespacedName{
					Namespace: testGatewayNamespace, Name: "ws-004-agentgateway",
				}, live); err != nil {
					return ""
				}
				return parseRegistrationEntry(live, "ws-004").Metadata[metadataKeyTokenBudget]
			}, pollTimeout, pollInterval).Should(Equal("200000"))

			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: testGatewayNamespace, Name: "ws-004-agentgateway",
			}, cm)).To(Succeed())
			Expect(parseRegistrationEntry(cm, "ws-004").KeyHash).
				To(Equal(participantkey.Hash(firstKey)),
					"rewriting a registration must not rotate the key it carries")
			Expect(cm.ResourceVersion).NotTo(Equal(firstResourceVersion),
				"an edited budget must reach the registration")
		})

		// The other half of the split: the write must still be skipped when
		// nothing about the rendered registration has changed, or every
		// resync would churn a ConfigMap the gateway is watching.
		It("does not rewrite the registration when nothing changed", func() {
			session := createSession("ws-013")

			Eventually(func() metav1.ConditionStatus {
				return sessionCondition(session, agentgatewayv1alpha1.ConditionReady)
			}, pollTimeout, pollInterval).Should(Equal(metav1.ConditionTrue))

			cm := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: testGatewayNamespace, Name: "ws-013-agentgateway",
			}, cm)).To(Succeed())
			firstResourceVersion := cm.ResourceVersion

			// The expiry is registered to the second. Let one pass, or an expiry
			// that moves with every reconcile could still look the same.
			time.Sleep(time.Second)

			// Restate the TTL in other units. That is a new generation of the
			// grant, so it is reconciled, and the expiry comes out the same.
			edited := updateObject(session, func(live *agentgatewayv1alpha1.AgentGatewaySession) {
				live.Spec.TTL = "240m"
			})

			// The status is written last, so by the time it reports the new
			// generation the registration has been dealt with.
			Eventually(func() int64 {
				got := &agentgatewayv1alpha1.AgentGatewaySession{}
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(session), got); err != nil {
					return 0
				}
				return got.Status.ObservedGeneration
			}, pollTimeout, pollInterval).Should(Equal(edited.Generation))

			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cm), cm)).To(Succeed())
			Expect(cm.ResourceVersion).To(Equal(firstResourceVersion),
				"an unchanged registration must not be rewritten")
		})
	})

	Describe("self-healing", func() {
		// The plaintext is unrecoverable once written, so a lost Secret cannot
		// be restored: a new key is generated and the registration updated,
		// which makes rotation the recovery path (ADR-0004).
		It("repairs a deleted Secret by generating a new key and updating the registration", func() {
			session := createSession("ws-005")

			Eventually(func() metav1.ConditionStatus {
				return sessionCondition(session, agentgatewayv1alpha1.ConditionReady)
			}, pollTimeout, pollInterval).Should(Equal(metav1.ConditionTrue))

			originalKey := readKey("ws-005")
			originalHash := participantkey.Hash(originalKey)

			secret := &corev1.Secret{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: workshopNamespace, Name: "ws-005-agentgateway",
			}, secret)).To(Succeed())
			Expect(k8sClient.Delete(ctx, secret)).To(Succeed())

			// A new key appears...
			Eventually(func() string {
				return readKeyOrEmpty("ws-005")
			}, pollTimeout, pollInterval).ShouldNot(Or(BeEmpty(), Equal(originalKey)))

			newKey := readKey("ws-005")

			// ...and the registration follows it, or the attendee would hold a
			// key the gateway does not know.
			Eventually(func() string {
				cm := &corev1.ConfigMap{}
				if err := k8sClient.Get(ctx, types.NamespacedName{
					Namespace: testGatewayNamespace, Name: "ws-005-agentgateway",
				}, cm); err != nil {
					return ""
				}
				return parseRegistrationEntry(cm, "ws-005").KeyHash
			}, pollTimeout, pollInterval).Should(Equal(participantkey.Hash(newKey)))

			cm := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: testGatewayNamespace, Name: "ws-005-agentgateway",
			}, cm)).To(Succeed())
			Expect(parseRegistrationEntry(cm, "ws-005").KeyHash).NotTo(Equal(originalHash))
		})

		// The limit of self-healing, and the defect that kept the e2e teardown
		// spec red: when a session ends, the garbage collector removes the
		// Secret because the session namespace owned it, and the watch above
		// cannot tell that from an accidental deletion. Repairing it there
		// resurrects a live credential, and because the namespace that owned it
		// is gone the replacement is unowned, so nothing will ever collect it.
		It("does not repair a Secret whose session namespace is terminating", func() {
			sessionNS := ensureSessionNamespace("ws-038")
			session := createSession("ws-038")

			Eventually(func() metav1.ConditionStatus {
				return sessionCondition(session, agentgatewayv1alpha1.ConditionReady)
			}, pollTimeout, pollInterval).Should(Equal(metav1.ConditionTrue))

			// The Secret is owned by the session namespace, which is what makes
			// the garbage collector remove it on a real cluster.
			secret := &corev1.Secret{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: workshopNamespace, Name: "ws-038-agentgateway",
			}, secret)).To(Succeed())
			Expect(secret.OwnerReferences).To(HaveLen(1))
			Expect(secret.OwnerReferences[0].Name).To(Equal(sessionNS.Name))

			// The session ends. envtest runs no namespace controller, so the
			// namespace stays Terminating, which is exactly the window the
			// garbage collector acts in on a real cluster.
			Expect(k8sClient.Delete(ctx, sessionNS)).To(Succeed())
			Eventually(func() bool {
				live := &corev1.Namespace{}
				if err := k8sClient.Get(ctx, types.NamespacedName{Name: "ws-038"}, live); err != nil {
					return false
				}
				return !live.DeletionTimestamp.IsZero()
			}, pollTimeout, pollInterval).Should(BeTrue())

			// Standing in for the collection a real garbage collector performs.
			Expect(k8sClient.Delete(ctx, secret)).To(Succeed())

			// The Secret must stay gone. Before the guard, the watch fired and
			// a replacement appeared within seconds, unowned and uncollectable.
			Consistently(func() bool {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Namespace: workshopNamespace, Name: "ws-038-agentgateway",
				}, &corev1.Secret{})
				return apierrors.IsNotFound(err)
			}, "5s", pollInterval).Should(BeTrue(),
				"a Secret collected with its session namespace must not be minted again")
		})
	})

	Describe("the token budget as an override", func() {
		// The whole point of dropping the schema default: an omitted budget has
		// to survive the round trip as absent, or no inherited value could ever
		// take effect because the controller could not tell it was omitted.
		It("accepts a grant that omits the budget, and reads it back as unset", func() {
			// No cluster-wide default, so the built-in constant is what an
			// omitted budget resolves to.
			setCatalogBudgets(nil)

			session := &agentgatewayv1alpha1.AgentGatewaySession{
				ObjectMeta: metav1.ObjectMeta{Name: "ws-014", Namespace: workshopNamespace},
				Spec: agentgatewayv1alpha1.AgentGatewaySessionSpec{
					CatalogRef: agentgatewayv1alpha1.CatalogReference{
						Name: agentgatewayv1alpha1.SingletonName,
					},
					TTL: "4h",
				},
			}
			Expect(k8sClient.Create(ctx, session)).To(Succeed())

			live := &agentgatewayv1alpha1.AgentGatewaySession{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: workshopNamespace, Name: "ws-014",
			}, live)).To(Succeed())
			Expect(live.Spec.TokenBudget).To(BeNil(),
				"an omitted budget must not be stamped with a default")

			// And it still resolves, so the ceiling an attendee is enforced at
			// is unchanged from before the field became nil-able.
			Expect(live.TokenBudget()).To(Equal(agentgatewayv1alpha1.DefaultTokenBudget))

			Eventually(func() int64 {
				got := &agentgatewayv1alpha1.AgentGatewaySession{}
				if err := k8sClient.Get(ctx, types.NamespacedName{
					Namespace: workshopNamespace, Name: "ws-014",
				}, got); err != nil {
					return 0
				}
				return got.Status.EffectiveTokenBudget
			}, pollTimeout, pollInterval).Should(Equal(agentgatewayv1alpha1.DefaultTokenBudget))
		})

		It("keeps the value a grant set explicitly", func() {
			session := createSession("ws-015")
			live := &agentgatewayv1alpha1.AgentGatewaySession{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: workshopNamespace, Name: session.Name,
			}, live)).To(Succeed())

			Expect(live.Spec.TokenBudget).NotTo(BeNil())
			Expect(*live.Spec.TokenBudget).To(Equal(int64(100000)))
		})

		// Zero stops being a legal value, so a client that strips zero values
		// yields a genuinely absent field rather than a ceiling of no tokens.
		It("rejects a budget of zero", func() {
			session := &agentgatewayv1alpha1.AgentGatewaySession{
				ObjectMeta: metav1.ObjectMeta{Name: "ws-016", Namespace: workshopNamespace},
				Spec: agentgatewayv1alpha1.AgentGatewaySessionSpec{
					CatalogRef: agentgatewayv1alpha1.CatalogReference{
						Name: agentgatewayv1alpha1.SingletonName,
					},
					TokenBudget: agentgatewayv1alpha1.TokenBudgetValue(0),
					TTL:         "4h",
				},
			}
			Expect(k8sClient.Create(ctx, session)).NotTo(Succeed(),
				"zero must be rejected by validation, not registered as a ceiling")
		})
	})

	Describe("inheriting the catalog's default budget", func() {
		// The mechanism that makes a catalog edit reach a running session: an
		// inheriting grant pins nothing, so the gateway falls through to the
		// shared descriptor row. Writing the resolved number here instead would
		// freeze it at the moment the grant was last reconciled.
		It("writes no budget metadata for a grant that omits its budget", func() {
			setCatalogBudgets(&agentgatewayv1alpha1.BudgetSpec{
				DefaultTokenBudget: agentgatewayv1alpha1.TokenBudgetValue(40000),
			})
			session := createSessionWithout("ws-017")

			Eventually(func() metav1.ConditionStatus {
				return sessionCondition(session, agentgatewayv1alpha1.ConditionReady)
			}, pollTimeout, pollInterval).Should(Equal(metav1.ConditionTrue))

			cm := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: testGatewayNamespace, Name: "ws-017-agentgateway",
			}, cm)).To(Succeed())

			entry := parseRegistrationEntry(cm, "ws-017")
			Expect(entry.Metadata).NotTo(HaveKey(metadataKeyTokenBudget),
				"an inheriting grant must pin no budget, or a catalog edit could not reach it")
			// The rest of the registration is unaffected.
			Expect(entry.Metadata).To(HaveKeyWithValue(metadataKeySession, "ws-017"))
			Expect(entry.Metadata).To(HaveKey(metadataKeyExpiresAt))
		})

		It("reports the inherited budget on the grant's status", func() {
			setCatalogBudgets(&agentgatewayv1alpha1.BudgetSpec{
				DefaultTokenBudget: agentgatewayv1alpha1.TokenBudgetValue(40000),
			})
			createSessionWithout("ws-018")

			// Status is where an operator looks first when asking why an
			// attendee got a 429, and for an inheriting grant it is the only
			// place the effective ceiling appears at all.
			Eventually(func() int64 {
				got := &agentgatewayv1alpha1.AgentGatewaySession{}
				if err := k8sClient.Get(ctx, types.NamespacedName{
					Namespace: workshopNamespace, Name: "ws-018",
				}, got); err != nil {
					return 0
				}
				return got.Status.EffectiveTokenBudget
			}, pollTimeout, pollInterval).Should(Equal(int64(40000)))
		})

		It("still pins the budget of a grant that asks for one, unaffected by the catalog", func() {
			setCatalogBudgets(&agentgatewayv1alpha1.BudgetSpec{
				DefaultTokenBudget: agentgatewayv1alpha1.TokenBudgetValue(40000),
			})
			session := createSession("ws-019")

			Eventually(func() metav1.ConditionStatus {
				return sessionCondition(session, agentgatewayv1alpha1.ConditionReady)
			}, pollTimeout, pollInterval).Should(Equal(metav1.ConditionTrue))

			cm := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: testGatewayNamespace, Name: "ws-019-agentgateway",
			}, cm)).To(Succeed())
			Expect(parseRegistrationEntry(cm, "ws-019").Metadata).
				To(HaveKeyWithValue(metadataKeyTokenBudget, "100000"),
					"a grant that asked for a budget must not be moved by the catalog's default")

			got := &agentgatewayv1alpha1.AgentGatewaySession{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: workshopNamespace, Name: "ws-019",
			}, got)).To(Succeed())
			Expect(got.Status.EffectiveTokenBudget).To(Equal(int64(100000)))
		})

		It("falls back to the built-in constant when the catalog declares no default", func() {
			setCatalogBudgets(nil)
			createSessionWithout("ws-020")

			Eventually(func() int64 {
				got := &agentgatewayv1alpha1.AgentGatewaySession{}
				if err := k8sClient.Get(ctx, types.NamespacedName{
					Namespace: workshopNamespace, Name: "ws-020",
				}, got); err != nil {
					return 0
				}
				return got.Status.EffectiveTokenBudget
			}, pollTimeout, pollInterval).Should(Equal(agentgatewayv1alpha1.DefaultTokenBudget))
		})

		// The property the whole design rests on: changing the cluster default
		// must not require reconciling grants or rewriting registrations.
		It("changes what an inheriting grant is enforced at without rewriting its registration", func() {
			setCatalogBudgets(&agentgatewayv1alpha1.BudgetSpec{
				DefaultTokenBudget: agentgatewayv1alpha1.TokenBudgetValue(40000),
			})
			session := createSessionWithout("ws-021")

			Eventually(func() metav1.ConditionStatus {
				return sessionCondition(session, agentgatewayv1alpha1.ConditionReady)
			}, pollTimeout, pollInterval).Should(Equal(metav1.ConditionTrue))

			cm := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: testGatewayNamespace, Name: "ws-021-agentgateway",
			}, cm)).To(Succeed())
			registrationVersion := cm.ResourceVersion

			setCatalogBudgets(&agentgatewayv1alpha1.BudgetSpec{
				DefaultTokenBudget: agentgatewayv1alpha1.TokenBudgetValue(70000),
			})

			// The registration is untouched: it carries no budget either way,
			// so there is nothing in it for the new default to change.
			Consistently(func() string {
				got := &corev1.ConfigMap{}
				if err := k8sClient.Get(ctx, types.NamespacedName{
					Namespace: testGatewayNamespace, Name: "ws-021-agentgateway",
				}, got); err != nil {
					return ""
				}
				return got.ResourceVersion
			}, "2s", pollInterval).Should(Equal(registrationVersion),
				"a catalog edit must not rewrite an inheriting grant's registration")
		})
	})

	Describe("the catalog's maximum budget", func() {
		// The trust boundary: the person who owns the provider credential and
		// pays for it decides the ceiling, and a workshop author writing
		// session.objects cannot exceed it.
		It("clamps a grant that asks for more, and still becomes Ready", func() {
			setCatalogBudgets(&agentgatewayv1alpha1.BudgetSpec{
				MaxTokenBudget: agentgatewayv1alpha1.TokenBudgetValue(20000),
			})
			session := createSession("ws-022") // asks for 100000

			// Ready, not rejected: rejecting would fail every attendee's
			// session at start, where clamping means the workshop still runs.
			Eventually(func() metav1.ConditionStatus {
				return sessionCondition(session, agentgatewayv1alpha1.ConditionReady)
			}, pollTimeout, pollInterval).Should(Equal(metav1.ConditionTrue))

			got := &agentgatewayv1alpha1.AgentGatewaySession{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: workshopNamespace, Name: "ws-022",
			}, got)).To(Succeed())
			Expect(got.Status.EffectiveTokenBudget).To(Equal(int64(20000)))

			// And the gateway enforces the clamped value, not the requested one.
			cm := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: testGatewayNamespace, Name: "ws-022-agentgateway",
			}, cm)).To(Succeed())
			Expect(parseRegistrationEntry(cm, "ws-022").Metadata).
				To(HaveKeyWithValue(metadataKeyTokenBudget, "20000"))
		})

		// Visible, or an author spends a workshop wondering why attendees hit a
		// limit earlier than they planned for.
		It("reports the clamp on the grant's status", func() {
			setCatalogBudgets(&agentgatewayv1alpha1.BudgetSpec{
				MaxTokenBudget: agentgatewayv1alpha1.TokenBudgetValue(20000),
			})
			session := createSession("ws-023")

			Eventually(func() metav1.ConditionStatus {
				return sessionCondition(session, agentgatewayv1alpha1.ConditionBudgetWithinLimits)
			}, pollTimeout, pollInterval).Should(Equal(metav1.ConditionFalse))

			got := &agentgatewayv1alpha1.AgentGatewaySession{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: workshopNamespace, Name: "ws-023",
			}, got)).To(Succeed())

			var clamp *metav1.Condition
			for i := range got.Status.Conditions {
				if got.Status.Conditions[i].Type == agentgatewayv1alpha1.ConditionBudgetWithinLimits {
					clamp = &got.Status.Conditions[i]
				}
			}
			Expect(clamp).NotTo(BeNil())
			Expect(clamp.Reason).To(Equal(agentgatewayv1alpha1.ReasonBudgetClamped))
			// Both numbers named, so the author can see what they asked for.
			Expect(clamp.Message).To(ContainSubstring("100000"))
			Expect(clamp.Message).To(ContainSubstring("20000"))
		})

		It("leaves a grant at or below the maximum alone", func() {
			setCatalogBudgets(&agentgatewayv1alpha1.BudgetSpec{
				MaxTokenBudget: agentgatewayv1alpha1.TokenBudgetValue(100000),
			})
			session := createSession("ws-024") // asks for exactly 100000

			Eventually(func() metav1.ConditionStatus {
				return sessionCondition(session, agentgatewayv1alpha1.ConditionBudgetWithinLimits)
			}, pollTimeout, pollInterval).Should(Equal(metav1.ConditionTrue))

			got := &agentgatewayv1alpha1.AgentGatewaySession{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: workshopNamespace, Name: "ws-024",
			}, got)).To(Succeed())
			Expect(got.Status.EffectiveTokenBudget).To(Equal(int64(100000)))
		})

		It("clamps nothing when the catalog sets no maximum", func() {
			setCatalogBudgets(nil)
			session := createSession("ws-025")

			Eventually(func() metav1.ConditionStatus {
				return sessionCondition(session, agentgatewayv1alpha1.ConditionBudgetWithinLimits)
			}, pollTimeout, pollInterval).Should(Equal(metav1.ConditionTrue))

			got := &agentgatewayv1alpha1.AgentGatewaySession{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: workshopNamespace, Name: "ws-025",
			}, got)).To(Succeed())
			Expect(got.Status.EffectiveTokenBudget).To(Equal(int64(100000)))
		})

		// The grant's status is where an operator looks to learn why an
		// attendee got a 429, so it has to follow an edited default as the
		// gateway does. The registration still must not change: enforcement
		// follows the shared descriptor row, not a rewrite per attendee.
		It("reports an edited default on an inheriting grant without rewriting its registration", func() {
			setCatalogBudgets(&agentgatewayv1alpha1.BudgetSpec{
				DefaultTokenBudget: agentgatewayv1alpha1.TokenBudgetValue(40000),
			})
			createSessionWithout("ws-037")

			status := func() agentgatewayv1alpha1.AgentGatewaySessionStatus {
				got := &agentgatewayv1alpha1.AgentGatewaySession{}
				if err := k8sClient.Get(ctx, types.NamespacedName{
					Namespace: workshopNamespace, Name: "ws-037",
				}, got); err != nil {
					return agentgatewayv1alpha1.AgentGatewaySessionStatus{}
				}
				return got.Status
			}
			Eventually(func() int64 { return status().EffectiveTokenBudget },
				pollTimeout, pollInterval).Should(Equal(int64(40000)))

			registration := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: testGatewayNamespace, Name: "ws-037-agentgateway",
			}, registration)).To(Succeed())
			registered := registration.ResourceVersion

			setCatalogBudgets(&agentgatewayv1alpha1.BudgetSpec{
				DefaultTokenBudget: agentgatewayv1alpha1.TokenBudgetValue(70000),
			})

			Eventually(func() int64 { return status().EffectiveTokenBudget },
				pollTimeout, pollInterval).Should(Equal(int64(70000)),
				"the status must report the budget the gateway enforces")

			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: testGatewayNamespace, Name: "ws-037-agentgateway",
			}, registration)).To(Succeed())
			Expect(registration.ResourceVersion).To(Equal(registered),
				"refreshing the status must not rewrite the registration")
		})

		// A ceiling that only binds grants created after it was set is not a
		// trust boundary. A grant that pinned its own budget bypasses the
		// shared descriptor row entirely, so nothing about it changes when the
		// catalog is edited unless the grant is reconciled.
		It("re-clamps a running session when the maximum is lowered", func() {
			setCatalogBudgets(nil)
			createSession("ws-036") // asks for 100000

			Eventually(func() int64 {
				got := &agentgatewayv1alpha1.AgentGatewaySession{}
				if err := k8sClient.Get(ctx, types.NamespacedName{
					Namespace: workshopNamespace, Name: "ws-036",
				}, got); err != nil {
					return 0
				}
				return got.Status.EffectiveTokenBudget
			}, pollTimeout, pollInterval).Should(Equal(int64(100000)))

			// The operator decides 100000 is more than they will pay for.
			setCatalogBudgets(&agentgatewayv1alpha1.BudgetSpec{
				MaxTokenBudget: agentgatewayv1alpha1.TokenBudgetValue(15000),
			})

			Eventually(func() int64 {
				got := &agentgatewayv1alpha1.AgentGatewaySession{}
				if err := k8sClient.Get(ctx, types.NamespacedName{
					Namespace: workshopNamespace, Name: "ws-036",
				}, got); err != nil {
					return 0
				}
				return got.Status.EffectiveTokenBudget
			}, pollTimeout, pollInterval).Should(Equal(int64(15000)),
				"a lowered maximum must reach sessions that already pinned a budget")

			// And the gateway is actually enforcing the lowered value, not just
			// status reporting it.
			Eventually(func() string {
				cm := &corev1.ConfigMap{}
				if err := k8sClient.Get(ctx, types.NamespacedName{
					Namespace: testGatewayNamespace, Name: "ws-036-agentgateway",
				}, cm); err != nil {
					return ""
				}
				return parseRegistrationEntry(cm, "ws-036").Metadata[metadataKeyTokenBudget]
			}, pollTimeout, pollInterval).Should(Equal("15000"))
		})

		// An operator cannot configure a default that exceeds their own
		// ceiling, so the row inheriting grants land on stays within it.
		It("bounds the catalog's own default by the maximum", func() {
			setCatalogBudgets(&agentgatewayv1alpha1.BudgetSpec{
				DefaultTokenBudget: agentgatewayv1alpha1.TokenBudgetValue(500000),
				MaxTokenBudget:     agentgatewayv1alpha1.TokenBudgetValue(30000),
			})
			createSessionWithout("ws-026")

			Eventually(func() int64 {
				got := &agentgatewayv1alpha1.AgentGatewaySession{}
				if err := k8sClient.Get(ctx, types.NamespacedName{
					Namespace: workshopNamespace, Name: "ws-026",
				}, got); err != nil {
					return 0
				}
				return got.Status.EffectiveTokenBudget
			}, pollTimeout, pollInterval).Should(Equal(int64(30000)))
		})
	})

	Describe("the budget window", func() {
		// Before this field existed the window was hourly while the grant
		// documented a session-lifetime cap, so an attendee in a two-hour
		// workshop silently received two full budgets.
		It("defaults to a day, which outlasts a workshop", func() {
			session := createSession("ws-027")

			Eventually(func() metav1.ConditionStatus {
				return sessionCondition(session, agentgatewayv1alpha1.ConditionReady)
			}, pollTimeout, pollInterval).Should(Equal(metav1.ConditionTrue))

			live := &agentgatewayv1alpha1.AgentGatewaySession{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: workshopNamespace, Name: "ws-027",
			}, live)).To(Succeed())
			Expect(live.Spec.BudgetWindow).To(Equal(agentgatewayv1alpha1.BudgetWindowDay))

			cm := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: testGatewayNamespace, Name: "ws-027-agentgateway",
			}, cm)).To(Succeed())
			Expect(parseRegistrationEntry(cm, "ws-027").Metadata).
				To(HaveKeyWithValue(metadataKeyBudgetWindow, "day"))
		})

		It("carries a declared window through to the registration", func() {
			session := &agentgatewayv1alpha1.AgentGatewaySession{
				ObjectMeta: metav1.ObjectMeta{Name: "ws-028", Namespace: workshopNamespace},
				Spec: agentgatewayv1alpha1.AgentGatewaySessionSpec{
					CatalogRef: agentgatewayv1alpha1.CatalogReference{
						Name: agentgatewayv1alpha1.SingletonName,
					},
					TokenBudget:  agentgatewayv1alpha1.TokenBudgetValue(5000),
					BudgetWindow: agentgatewayv1alpha1.BudgetWindowHour,
					TTL:          "4h",
				},
			}
			Expect(k8sClient.Create(ctx, session)).To(Succeed())

			Eventually(func() string {
				cm := &corev1.ConfigMap{}
				if err := k8sClient.Get(ctx, types.NamespacedName{
					Namespace: testGatewayNamespace, Name: "ws-028-agentgateway",
				}, cm); err != nil {
					return ""
				}
				return parseRegistrationEntry(cm, "ws-028").Metadata[metadataKeyBudgetWindow]
			}, pollTimeout, pollInterval).Should(Equal("hour"))
		})

		It("rejects a window that is not a unit the rate limiter accepts", func() {
			session := &agentgatewayv1alpha1.AgentGatewaySession{
				ObjectMeta: metav1.ObjectMeta{Name: "ws-029", Namespace: workshopNamespace},
				Spec: agentgatewayv1alpha1.AgentGatewaySessionSpec{
					CatalogRef: agentgatewayv1alpha1.CatalogReference{
						Name: agentgatewayv1alpha1.SingletonName,
					},
					BudgetWindow: agentgatewayv1alpha1.BudgetWindow("fortnight"),
					TTL:          "4h",
				},
			}
			Expect(k8sClient.Create(ctx, session)).NotTo(Succeed())
		})

		// The two fields answer different questions and must not be entangled:
		// how long a budget lasts, and how long the key works at all.
		It("keeps the TTL's own pattern and default, unchanged by the window", func() {
			session := &agentgatewayv1alpha1.AgentGatewaySession{
				ObjectMeta: metav1.ObjectMeta{Name: "ws-030", Namespace: workshopNamespace},
				Spec: agentgatewayv1alpha1.AgentGatewaySessionSpec{
					CatalogRef: agentgatewayv1alpha1.CatalogReference{
						Name: agentgatewayv1alpha1.SingletonName,
					},
					// A free-form duration the window enum would reject.
					TTL: "90m",
				},
			}
			Expect(k8sClient.Create(ctx, session)).To(Succeed())

			live := &agentgatewayv1alpha1.AgentGatewaySession{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: workshopNamespace, Name: "ws-030",
			}, live)).To(Succeed())
			Expect(live.Spec.TTL).To(Equal("90m"))
			Expect(live.Spec.BudgetWindow).To(Equal(agentgatewayv1alpha1.BudgetWindowDay),
				"the window defaults independently of the TTL")

			// And the expiry still follows the TTL, not the window.
			Eventually(func() *metav1.Time {
				got := &agentgatewayv1alpha1.AgentGatewaySession{}
				if err := k8sClient.Get(ctx, types.NamespacedName{
					Namespace: workshopNamespace, Name: "ws-030",
				}, got); err != nil {
					return nil
				}
				return got.Status.ExpiresAt
			}, pollTimeout, pollInterval).ShouldNot(BeNil())

			got := &agentgatewayv1alpha1.AgentGatewaySession{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: workshopNamespace, Name: "ws-030",
			}, got)).To(Succeed())
			Expect(got.Status.ExpiresAt.Sub(got.CreationTimestamp.Time)).
				To(Equal(90 * time.Minute))
		})
	})

	Describe("cost budgets", func() {
		// No pricing data is maintained by this project, so no spend ceiling is
		// imposed unless someone asks for one.
		It("configures no cost ceiling when nobody asks for one", func() {
			setCatalogBudgets(nil)
			session := createSession("ws-031")

			Eventually(func() metav1.ConditionStatus {
				return sessionCondition(session, agentgatewayv1alpha1.ConditionReady)
			}, pollTimeout, pollInterval).Should(Equal(metav1.ConditionTrue))

			cm := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: testGatewayNamespace, Name: "ws-031-agentgateway",
			}, cm)).To(Succeed())
			Expect(parseRegistrationEntry(cm, "ws-031").Metadata).
				NotTo(HaveKey(metadataKeyCostBudget))

			got := &agentgatewayv1alpha1.AgentGatewaySession{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: workshopNamespace, Name: "ws-031",
			}, got)).To(Succeed())
			Expect(got.Status.EffectiveCostBudget).To(BeEmpty())
		})

		It("carries a grant's cost budget to the registration in micro-dollars", func() {
			setCatalogBudgets(nil)
			session := &agentgatewayv1alpha1.AgentGatewaySession{
				ObjectMeta: metav1.ObjectMeta{Name: "ws-032", Namespace: workshopNamespace},
				Spec: agentgatewayv1alpha1.AgentGatewaySessionSpec{
					CatalogRef: agentgatewayv1alpha1.CatalogReference{
						Name: agentgatewayv1alpha1.SingletonName,
					},
					CostBudget: "0.50",
					TTL:        "4h",
				},
			}
			Expect(k8sClient.Create(ctx, session)).To(Succeed())

			Eventually(func() string {
				cm := &corev1.ConfigMap{}
				if err := k8sClient.Get(ctx, types.NamespacedName{
					Namespace: testGatewayNamespace, Name: "ws-032-agentgateway",
				}, cm); err != nil {
					return ""
				}
				return parseRegistrationEntry(cm, "ws-032").Metadata[metadataKeyCostBudget]
			}, pollTimeout, pollInterval).Should(Equal("500000"))

			got := &agentgatewayv1alpha1.AgentGatewaySession{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: workshopNamespace, Name: "ws-032",
			}, got)).To(Succeed())
			Expect(got.Status.EffectiveCostBudget).To(Equal("$0.50"))
			// The token budget is enforced alongside it, not replaced by it.
			Expect(got.Status.EffectiveTokenBudget).To(Equal(agentgatewayv1alpha1.DefaultTokenBudget))
		})

		It("inherits the catalog's default cost budget", func() {
			setCatalogBudgets(&agentgatewayv1alpha1.BudgetSpec{
				DefaultCostBudget: "0.25",
			})
			createSession("ws-033")

			Eventually(func() string {
				got := &agentgatewayv1alpha1.AgentGatewaySession{}
				if err := k8sClient.Get(ctx, types.NamespacedName{
					Namespace: workshopNamespace, Name: "ws-033",
				}, got); err != nil {
					return ""
				}
				return got.Status.EffectiveCostBudget
			}, pollTimeout, pollInterval).Should(Equal("$0.25"))
		})

		It("clamps a cost budget above the catalog's maximum, and still becomes Ready", func() {
			setCatalogBudgets(&agentgatewayv1alpha1.BudgetSpec{
				MaxCostBudget: "1.00",
			})
			session := &agentgatewayv1alpha1.AgentGatewaySession{
				ObjectMeta: metav1.ObjectMeta{Name: "ws-034", Namespace: workshopNamespace},
				Spec: agentgatewayv1alpha1.AgentGatewaySessionSpec{
					CatalogRef: agentgatewayv1alpha1.CatalogReference{
						Name: agentgatewayv1alpha1.SingletonName,
					},
					CostBudget: "5.00",
					TTL:        "4h",
				},
			}
			Expect(k8sClient.Create(ctx, session)).To(Succeed())

			Eventually(func() metav1.ConditionStatus {
				return sessionCondition(session, agentgatewayv1alpha1.ConditionReady)
			}, pollTimeout, pollInterval).Should(Equal(metav1.ConditionTrue))

			got := &agentgatewayv1alpha1.AgentGatewaySession{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: workshopNamespace, Name: "ws-034",
			}, got)).To(Succeed())
			Expect(got.Status.EffectiveCostBudget).To(Equal("$1.00"))

			var clamp *metav1.Condition
			for i := range got.Status.Conditions {
				if got.Status.Conditions[i].Type == agentgatewayv1alpha1.ConditionBudgetWithinLimits {
					clamp = &got.Status.Conditions[i]
				}
			}
			Expect(clamp).NotTo(BeNil())
			Expect(clamp.Status).To(Equal(metav1.ConditionFalse))
			Expect(clamp.Message).To(ContainSubstring("$5.00"))
			Expect(clamp.Message).To(ContainSubstring("$1.00"))
		})

		// No floating-point field belongs in a custom resource, so the API
		// server rejects anything that is not a plain decimal string.
		It("rejects a malformed cost budget", func() {
			session := &agentgatewayv1alpha1.AgentGatewaySession{
				ObjectMeta: metav1.ObjectMeta{Name: "ws-035", Namespace: workshopNamespace},
				Spec: agentgatewayv1alpha1.AgentGatewaySessionSpec{
					CatalogRef: agentgatewayv1alpha1.CatalogReference{
						Name: agentgatewayv1alpha1.SingletonName,
					},
					CostBudget: "$5.00",
					TTL:        "4h",
				},
			}
			Expect(k8sClient.Create(ctx, session)).NotTo(Succeed())
		})
	})

	Describe("placement", func() {
		// Without `namespace: $(workshop_namespace)` the grant lands in the
		// session namespace, the Secret follows it there, and the attendee's
		// pod wedges in CreateContainerConfigError with no useful diagnostic.
		It("rejects a grant in a session namespace, with an explanatory condition and no objects", func() {
			sessionNS := ensureSessionNamespace("ws-006")

			session := &agentgatewayv1alpha1.AgentGatewaySession{
				ObjectMeta: metav1.ObjectMeta{Name: "ws-006", Namespace: sessionNS.Name},
				Spec: agentgatewayv1alpha1.AgentGatewaySessionSpec{
					CatalogRef:  agentgatewayv1alpha1.CatalogReference{Name: agentgatewayv1alpha1.SingletonName},
					TokenBudget: agentgatewayv1alpha1.TokenBudgetValue(100000),
				},
			}
			Expect(k8sClient.Create(ctx, session)).To(Succeed())

			Eventually(func() string {
				return sessionConditionReason(session, agentgatewayv1alpha1.ConditionPlacementValid)
			}, pollTimeout, pollInterval).Should(Equal(agentgatewayv1alpha1.ReasonWrongNamespace))

			got := &agentgatewayv1alpha1.AgentGatewaySession{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: sessionNS.Name, Name: "ws-006",
			}, got)).To(Succeed())

			Expect(got.Status.Phase).To(Equal(agentgatewayv1alpha1.SessionRejected))

			// The message has to tell the author what to change, since this is
			// the error they will actually hit.
			message := sessionConditionMessage(session, agentgatewayv1alpha1.ConditionPlacementValid)
			Expect(message).To(ContainSubstring("$(workshop_namespace)"))
			Expect(message).To(ContainSubstring("session namespace"))

			// Nothing may be created: a Secret here would be unreachable, and a
			// registration would be a live credential for a session that never
			// starts.
			Consistently(func() bool {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Namespace: sessionNS.Name, Name: "ws-006-agentgateway",
				}, &corev1.Secret{})
				return apierrors.IsNotFound(err)
			}, 2*time.Second, pollInterval).Should(BeTrue())

			err := k8sClient.Get(ctx, types.NamespacedName{
				Namespace: testGatewayNamespace, Name: "ws-006-agentgateway",
			}, &corev1.ConfigMap{})
			Expect(apierrors.IsNotFound(err)).To(BeTrue(),
				"a rejected grant must not register a key")
		})
	})

	Describe("the external address", func() {
		secretData := func(name string) func() map[string]string {
			return func() map[string]string {
				secret := &corev1.Secret{}
				if err := k8sClient.Get(ctx, types.NamespacedName{
					Namespace: workshopNamespace, Name: name + agentgatewayv1alpha1.SecretSuffix,
				}, secret); err != nil {
					return nil
				}
				data := map[string]string{}
				for k, v := range secret.Data {
					data[k] = string(v)
				}
				return data
			}
		}

		// Absent rather than empty or a copy of base-url, so a workshop that
		// needs it fails at start and says what is missing.
		It("is left out when the platform declares none", func() {
			session := createSession("ws-ext-1")
			Eventually(func() metav1.ConditionStatus {
				return sessionCondition(session, agentgatewayv1alpha1.ConditionReady)
			}, pollTimeout, pollInterval).Should(Equal(metav1.ConditionTrue))
			Expect(secretData("ws-ext-1")()).NotTo(HaveKey(agentgatewayv1alpha1.SecretKeyExternalBaseURL))
		})

		It("reaches a running session, and leaves it, without touching its key or base-url", func() {
			createSession("ws-ext-2")
			data := secretData("ws-ext-2")
			Eventually(data, pollTimeout, pollInterval).Should(HaveKey(agentgatewayv1alpha1.SecretKeyAPIKey))
			before := data()

			setCatalogExternalURL("https://llm.example.com")
			Eventually(data, pollTimeout, pollInterval).Should(
				HaveKeyWithValue(agentgatewayv1alpha1.SecretKeyExternalBaseURL, "https://llm.example.com/v1"))
			Expect(data()).To(HaveKeyWithValue(agentgatewayv1alpha1.SecretKeyAPIKey, before[agentgatewayv1alpha1.SecretKeyAPIKey]))
			Expect(data()).To(HaveKeyWithValue(agentgatewayv1alpha1.SecretKeyBaseURL, testGatewayURL+"/v1"))

			setCatalogExternalURL("")
			Eventually(data, pollTimeout, pollInterval).Should(Equal(before))
		})
	})

	Describe("status", func() {
		// Status is what someone debugging a session reads, and what they paste
		// when asking for help, so it must be useful and must not be a
		// credential leak.
		It("reports the Secret name and gateway URL, and never the key or its hash", func() {
			session := createSession("ws-007")

			Eventually(func() metav1.ConditionStatus {
				return sessionCondition(session, agentgatewayv1alpha1.ConditionReady)
			}, pollTimeout, pollInterval).Should(Equal(metav1.ConditionTrue))

			got := &agentgatewayv1alpha1.AgentGatewaySession{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: workshopNamespace, Name: "ws-007",
			}, got)).To(Succeed())

			Expect(got.Status.SecretRef).NotTo(BeNil())
			Expect(got.Status.SecretRef.Name).To(Equal("ws-007-agentgateway"))
			Expect(got.Status.GatewayURL).To(Equal(testGatewayURL+"/v1"),
				"the status reports the base URL as the Secret has it")
			Expect(got.Status.Phase).To(Equal(agentgatewayv1alpha1.SessionReady))

			// A TTL backstop, so the key expires even if cleanup never runs.
			Expect(got.Status.ExpiresAt).NotTo(BeNil())
			Expect(got.Status.ExpiresAt.Time).To(BeTemporally(">", got.CreationTimestamp.Time))

			// Nothing in the serialised status may contain the key or its hash.
			key := readKey("ws-007")
			raw, err := json.Marshal(got.Status)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(raw)).NotTo(ContainSubstring(key))
			Expect(string(raw)).NotTo(ContainSubstring(participantkey.Hash(key)))
			Expect(string(raw)).NotTo(ContainSubstring("sha256:"))
		})

		It("progresses its conditions as each step completes", func() {
			session := createSession("ws-008")

			Eventually(func() metav1.ConditionStatus {
				return sessionCondition(session, agentgatewayv1alpha1.ConditionReady)
			}, pollTimeout, pollInterval).Should(Equal(metav1.ConditionTrue))

			for _, condType := range []string{
				agentgatewayv1alpha1.ConditionPlacementValid,
				agentgatewayv1alpha1.ConditionCatalogAvailable,
				agentgatewayv1alpha1.ConditionSecretWritten,
				agentgatewayv1alpha1.ConditionKeyRegistered,
				agentgatewayv1alpha1.ConditionReady,
			} {
				Expect(sessionCondition(session, condType)).To(Equal(metav1.ConditionTrue),
					"condition %s should be True once the session is ready", condType)
			}
		})
	})

	Describe("teardown", func() {
		It("removes the registration and releases the finalizer", func() {
			session := createSession("ws-009")

			Eventually(func() metav1.ConditionStatus {
				return sessionCondition(session, agentgatewayv1alpha1.ConditionReady)
			}, pollTimeout, pollInterval).Should(Equal(metav1.ConditionTrue))

			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: testGatewayNamespace, Name: "ws-009-agentgateway",
			}, &corev1.ConfigMap{})).To(Succeed())

			live := &agentgatewayv1alpha1.AgentGatewaySession{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: workshopNamespace, Name: "ws-009",
			}, live)).To(Succeed())
			Expect(k8sClient.Delete(ctx, live)).To(Succeed())

			// The registration goes...
			Eventually(func() bool {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Namespace: testGatewayNamespace, Name: "ws-009-agentgateway",
				}, &corev1.ConfigMap{})
				return apierrors.IsNotFound(err)
			}, pollTimeout, pollInterval).Should(BeTrue())

			// ...and the finalizer is released, so the object actually goes
			// away rather than sitting in Terminating.
			Eventually(func() bool {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Namespace: workshopNamespace, Name: "ws-009",
				}, &agentgatewayv1alpha1.AgentGatewaySession{})
				return apierrors.IsNotFound(err)
			}, pollTimeout, pollInterval).Should(BeTrue())
		})

		// The bounded window. A finalizer that cannot complete holds the whole
		// session namespace in Terminating, which is worse than leaking a hash
		// whose plaintext is already gone (ADR-0002).
		//
		// Cleanup is made to fail by giving the registration a finalizer of its
		// own that nothing removes: the delete is accepted but never completes,
		// so the operator's cleanup can never succeed however long it retries.
		It("releases the finalizer once the bounded window expires, even when cleanup keeps failing", func() {
			session := createSession("ws-011")

			Eventually(func() metav1.ConditionStatus {
				return sessionCondition(session, agentgatewayv1alpha1.ConditionReady)
			}, pollTimeout, pollInterval).Should(Equal(metav1.ConditionTrue))

			// Wedge the registration: a finalizer nothing will ever remove means
			// the delete is accepted but never completes, so the ConfigMap
			// stays and the operator's cleanup can never succeed.
			updateObject(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
				Namespace: testGatewayNamespace, Name: "ws-011-agentgateway",
			}}, func(live *corev1.ConfigMap) {
				live.Finalizers = []string{"example.test/never-removed"}
			})

			live := &agentgatewayv1alpha1.AgentGatewaySession{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: workshopNamespace, Name: "ws-011",
			}, live)).To(Succeed())
			Expect(k8sClient.Delete(ctx, live)).To(Succeed())

			// The grant must go away regardless, once the window has passed.
			// Without the bound this would hang forever, holding the namespace.
			Eventually(func() bool {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Namespace: workshopNamespace, Name: "ws-011",
				}, &agentgatewayv1alpha1.AgentGatewaySession{})
				return apierrors.IsNotFound(err)
			}, pollTimeout, pollInterval).Should(BeTrue(),
				"the finalizer must give up rather than wedge the session namespace")

			// And it gave up rather than succeeding: the registration is still
			// there, in Terminating, which is the leak the bound trades for.
			stuck := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: testGatewayNamespace, Name: "ws-011-agentgateway",
			}, stuck)).To(Succeed())
			Expect(stuck.DeletionTimestamp).NotTo(BeNil(),
				"the registration should have been asked to delete")

			// Recoverable by the documented sweep: the labels make it findable.
			Expect(stuck.Labels).To(HaveKeyWithValue(agentgatewayv1alpha1.SessionLabel, "ws-011"))

			// Let the fixture clean up.
			stuck.Finalizers = nil
			Expect(k8sClient.Update(ctx, stuck)).To(Succeed())
		})

		// A gateway namespace that is gone means the registration is gone with
		// it. Counted as success rather than retried, so platform teardown does
		// not strand every session behind a finalizer.
		It("treats a missing gateway namespace as cleanup success", func() {
			session := createSession("ws-010")

			Eventually(func() metav1.ConditionStatus {
				return sessionCondition(session, agentgatewayv1alpha1.ConditionReady)
			}, pollTimeout, pollInterval).Should(Equal(metav1.ConditionTrue))

			// Point the platform at a namespace that does not exist, which is
			// what a torn-down platform looks like to this reconciler.
			platform := &agentgatewayv1alpha1.AgentGatewayPlatform{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name: agentgatewayv1alpha1.SingletonName,
			}, platform)).To(Succeed())
			platform.Status.GatewayNamespace = "agentgateway-system-gone"
			Expect(k8sClient.Status().Update(ctx, platform)).To(Succeed())

			live := &agentgatewayv1alpha1.AgentGatewaySession{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: workshopNamespace, Name: "ws-010",
			}, live)).To(Succeed())
			Expect(k8sClient.Delete(ctx, live)).To(Succeed())

			Eventually(func() bool {
				err := k8sClient.Get(ctx, types.NamespacedName{
					Namespace: workshopNamespace, Name: "ws-010",
				}, &agentgatewayv1alpha1.AgentGatewaySession{})
				return apierrors.IsNotFound(err)
			}, pollTimeout, pollInterval).Should(BeTrue(),
				"a missing gateway namespace must not strand the session behind its finalizer")
		})
	})
})

// parseRegistrationEntry reads one entry out of a registration ConfigMap.
func parseRegistrationEntry(cm *corev1.ConfigMap, sessionName string) registrationEntry {
	GinkgoHelper()

	raw, ok := cm.Data[sessionName]
	Expect(ok).To(BeTrue(), "registration has no entry named %q", sessionName)

	entry, err := parseRegistration(raw)
	Expect(err).NotTo(HaveOccurred())
	return entry
}
