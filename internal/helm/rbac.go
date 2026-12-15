package helm

// What installing agentgateway takes, and nothing else this operator does.
//
// A role of its own, which the chart grants unless agentgateway.install is
// false: a platform that runs on somebody else's agentgateway needs none of it
// (ADR-0010). agentgateway's charts ship their own RBAC, and Kubernetes forbids
// creating a role granting permissions the creator lacks, hence bind and
// escalate on ClusterRoles, approximately cluster-admin equivalent and stated
// plainly in the chart's README (ADR-0005).
//
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterroles;clusterrolebindings;roles;rolebindings,verbs=get;list;watch;create;update;patch;delete;bind;escalate
// +kubebuilder:rbac:groups=apiextensions.k8s.io,resources=customresourcedefinitions,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=serviceaccounts,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=apps,resources=daemonsets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=policy,resources=poddisruptionbudgets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=autoscaling,resources=horizontalpodautoscalers,verbs=get;list;watch;create;update;patch;delete
