package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"syscall"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	v1 "sigs.k8s.io/gateway-api/apis/v1"
	gwclient "sigs.k8s.io/gateway-api/pkg/client/clientset/versioned"
	gwinformers "sigs.k8s.io/gateway-api/pkg/client/informers/externalversions"
	gwlisters "sigs.k8s.io/gateway-api/pkg/client/listers/apis/v1"
)

// TargetGroup matches the Prometheus HTTP SD format
type TargetGroup struct {
	Targets []string          `json:"targets"`
	Labels  map[string]string `json:"labels"`
}

type DiscoveryServer struct {
	lister                     gwlisters.HTTPRouteLister
	gatewayLister              gwlisters.GatewayLister
	dynamicClient              dynamic.Interface
	labels                     map[string]string
	annotationIncludePattern    *regexp.Regexp
	annotationExcludePattern    *regexp.Regexp
}

// gatewayInfo holds information about a gateway and its listener
type gatewayInfo struct {
	gateway  *v1.Gateway
	protocol string
	port     string
}

// ListenerInfo holds protocol and port information from a listener
type ListenerInfo struct {
	Protocol string
	Port     string
}

func main() {
	var config *rest.Config
	var err error

	kubeconfig := os.Getenv("KUBECONFIG")
	if kubeconfig != "" {
		config, err = clientcmd.BuildConfigFromFlags("", kubeconfig)
	} else {
		config, err = rest.InClusterConfig()
	}
	if err != nil {
		slog.Error("Failed to create config", slog.String("error", err.Error()))
		os.Exit(1)
	}

	clientSet, err := gwclient.NewForConfig(config)
	if err != nil {
		slog.Error("Failed to create gateway client", slog.String("error", err.Error()))
		os.Exit(1)
	}

	dynamicClient, err := dynamic.NewForConfig(config)
	if err != nil {
		slog.Error("Failed to create dynamic client", slog.String("error", err.Error()))
		os.Exit(1)
	}

	factory := gwinformers.NewSharedInformerFactory(clientSet, time.Minute*10)
	httpRouteInformer := factory.Gateway().V1().HTTPRoutes()
	gatewayInformer := factory.Gateway().V1().Gateways()

	routeLabels := make(map[string]string)
	pairs := strings.SplitSeq(os.Getenv("ROUTE_LABELS"), ",")
	for pair := range pairs {
		kv := strings.SplitN(pair, "=", 2)
		if len(kv) == 2 {
			key := strings.TrimSpace(kv[0])
			val := strings.TrimSpace(kv[1])
			if _, ok := routeLabels[key]; ok {
				slog.Warn("Duplicate route label key, using as new value", slog.String("key", key), slog.String("value", val))
			}
			routeLabels[key] = val
		}
	}

	// Compile annotation filter patterns
	var annotationIncludePattern *regexp.Regexp
	var annotationExcludePattern *regexp.Regexp
	
	if includePattern := os.Getenv("ANNOTATION_FILTER_INCLUDE"); includePattern != "" {
		var err error
		annotationIncludePattern, err = regexp.Compile(includePattern)
		if err != nil {
			slog.Error("Failed to compile ANNOTATION_FILTER_INCLUDE pattern", slog.String("error", err.Error()))
			os.Exit(1)
		}
	}
	
	if excludePattern := os.Getenv("ANNOTATION_FILTER_EXCLUDE"); excludePattern != "" {
		var err error
		annotationExcludePattern, err = regexp.Compile(excludePattern)
		if err != nil {
			slog.Error("Failed to compile ANNOTATION_FILTER_EXCLUDE pattern", slog.String("error", err.Error()))
			os.Exit(1)
		}
	}

	server := &DiscoveryServer{
		lister:                  httpRouteInformer.Lister(),
		gatewayLister:           gatewayInformer.Lister(),
		dynamicClient:           dynamicClient,
		labels:                  routeLabels,
		annotationIncludePattern: annotationIncludePattern,
		annotationExcludePattern: annotationExcludePattern,
	}

	stopCh := make(chan struct{})
	factory.Start(stopCh)
	factory.WaitForCacheSync(stopCh)

	http.HandleFunc("/targets", server.handleDiscovery)
	http.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	httpServer := &http.Server{
		Addr: ":" + port,
	}

	slog.Info("Starting discovery server", slog.String("port", port))

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)

	go func() {
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("Server error", slog.String("error", err.Error()))
		}
	}()

	<-sigCh
	slog.Info("Shutdown signal received, starting graceful shutdown")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := httpServer.Shutdown(ctx); err != nil {
		slog.Error("Server shutdown error", slog.String("error", err.Error()))
	}

	close(stopCh)

	slog.Info("Server shut down successfully")
}

// extractListenerInfo processes a listener and returns protocol and port information
func extractListenerInfo(listener v1.Listener) ListenerInfo {
	info := ListenerInfo{}

	switch listener.Protocol {
	case v1.HTTPProtocolType:
		info.Protocol = "http"
		if listener.Port != 80 {
			info.Port = fmt.Sprintf(":%d", listener.Port)
		}
	case v1.HTTPSProtocolType:
		info.Protocol = "https"
		if listener.Port != 443 {
			info.Port = fmt.Sprintf(":%d", listener.Port)
		}
	}

	return info
}

// getParentListenerInfo retrieves listener information from a parent reference
func (s *DiscoveryServer) getParentListenerInfo(ctx context.Context, ref v1.ParentReference, namespace string) (*v1.Gateway, *ListenerInfo, error) {
	// Determine the kind of parent resource (default to Gateway)
	kind := v1.Kind("Gateway")
	if ref.Kind != nil {
		kind = *ref.Kind
	}

	switch kind {
	case "Gateway":
		gw, err := s.gatewayLister.Gateways(namespace).Get(string(ref.Name))
		if err != nil {
			return nil, nil, fmt.Errorf("failed to get gateway: %w", err)
		}
		return gw, s.findGatewayListener(gw.Spec.Listeners, ref.SectionName), nil
	case "ListenerSet":
		ls, err := s.dynamicClient.Resource(schema.GroupVersionResource{
			Group:    "gateway.networking.k8s.io",
			Version:  "v1",
			Resource: "listenersets",
		}).Namespace(namespace).Get(ctx, string(ref.Name), metav1.GetOptions{})
		if err != nil {
			return nil, nil, fmt.Errorf("failed to get listener set: %w", err)
		}

		// Convert unstructured ListenerSet to structured
		lsStruct := &v1.ListenerSet{}
		err = runtime.DefaultUnstructuredConverter.FromUnstructured(ls.Object, lsStruct)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to convert listener set: %w", err)
		}

		var ns string
		if lsStruct.Spec.ParentRef.Namespace != nil {
			ns = string(*lsStruct.Spec.ParentRef.Namespace)
		} else {
			ns = lsStruct.Namespace
		}

		gw, err := s.gatewayLister.Gateways(ns).Get(string(lsStruct.Spec.ParentRef.Name))
		if err != nil {
			return nil, nil, fmt.Errorf("failed to get parent gateway for listener set: %w", err)
		}
		return gw, s.findListenerSetListener(lsStruct.Spec.Listeners, ref.SectionName), nil
	case "XListenerSet":
		ls, err := s.dynamicClient.Resource(schema.GroupVersionResource{
			Group:    "gateway.networking.x-k8s.io",
			Version:  "v1alpha1",
			Resource: "xlistenersets",
		}).Namespace(namespace).Get(ctx, string(ref.Name), metav1.GetOptions{})
		if err != nil {
			return nil, nil, fmt.Errorf("failed to get listener set: %w", err)
		}

		// Convert unstructured ListenerSet to structured
		lsStruct := &v1.ListenerSet{}
		err = runtime.DefaultUnstructuredConverter.FromUnstructured(ls.Object, lsStruct)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to convert listener set: %w", err)
		}

		var ns string
		if lsStruct.Spec.ParentRef.Namespace != nil {
			ns = string(*lsStruct.Spec.ParentRef.Namespace)
		} else {
			ns = lsStruct.Namespace
		}

		gw, err := s.gatewayLister.Gateways(ns).Get(string(lsStruct.Spec.ParentRef.Name))
		if err != nil {
			return nil, nil, fmt.Errorf("failed to get parent gateway for listener set: %w", err)
		}
		return gw, s.findListenerSetListener(lsStruct.Spec.Listeners, ref.SectionName), nil
	default:
		return nil, nil, fmt.Errorf("unsupported parent kind: %s", kind)
	}
}

// findGatewayListener finds a listener in Gateway listeners by section name
func (s *DiscoveryServer) findGatewayListener(listeners []v1.Listener, sectionName *v1.SectionName) *ListenerInfo {
	for _, listener := range listeners {
		if sectionName != nil && *sectionName != listener.Name {
			continue
		}

		return new(extractListenerInfo(listener))
	}
	return nil
}

// findListenerSetListener finds a listener in ListenerSet listeners by section name
func (s *DiscoveryServer) findListenerSetListener(listeners []v1.ListenerEntry, sectionName *v1.SectionName) *ListenerInfo {
	for _, listener := range listeners {
		if sectionName != nil && *sectionName != listener.Name {
			continue
		}

		return new(extractListenerInfo(v1.Listener(listener)))
	}
	return nil
}

func (s *DiscoveryServer) handleDiscovery(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	routes, err := s.lister.List(labels.Everything())
	if err != nil {
		http.Error(w, "Failed to list routes", http.StatusInternalServerError)
		return
	}

	var groups []TargetGroup

	for _, route := range routes {
		// Check if route matches the configured labels
		if !s.matchLabels(route.Labels) {
			continue
		}

		// Map to store gateway key -> gateway info for deduplication
		gatewayMap := make(map[string]*gatewayInfo)

		// Process all parent references
		for _, ref := range route.Spec.ParentRefs {
			namespace := route.Namespace
			if ref.Namespace != nil {
				namespace = string(*ref.Namespace)
			}

			// Get listener information and parent gateway
			gw, listenerInfo, err := s.getParentListenerInfo(ctx, ref, namespace)
			if err != nil {
				slog.Warn("Failed to get parent listener info", slog.String("error", err.Error()), slog.String("route", route.Name))
				continue
			}

			if gw == nil || listenerInfo == nil {
				continue
			}

			// Create a unique key for the gateway
			gwKey := fmt.Sprintf("%s/%s", gw.Namespace, gw.Name)

			// Store gateway info if not already present
			if _, exists := gatewayMap[gwKey]; !exists {
				gatewayMap[gwKey] = &gatewayInfo{
					gateway:  gw,
					protocol: listenerInfo.Protocol,
					port:     listenerInfo.Port,
				}
			}
		}

		// If no valid parents found, skip this route
		if len(gatewayMap) == 0 {
			continue
		}

		// Build target URLs from hostnames
		targets := s.buildTargets(route.Spec.Hostnames, "")

		if len(targets) > 0 {
			// Extract all paths from rules (always returns at least "/")
			paths := s.extractPathsFromRules(route.Spec.Rules)

			// Create a separate target group for each gateway and path
			for _, gwInfo := range gatewayMap {
				port := gwInfo.port
				protocol := gwInfo.protocol

				// Build targets with port for this gateway
				gatewayTargets := s.buildTargets(route.Spec.Hostnames, port)

				for _, path := range paths {
					// Base labels
					baseLabels := map[string]string{
						"namespace":     route.Namespace,
						"scheme":        protocol,
						"path":          path,
						"name":          route.Name,
						"gw_name":       gwInfo.gateway.Name,
						"gw_namespace":  gwInfo.gateway.Namespace,
						"gw_class_name": string(gwInfo.gateway.Spec.GatewayClassName),
					}

					// Add annotations as labels with prefix
					annotationLabels := s.annotationsToLabels(route.Annotations, "httproute_annotation_")
					for k, v := range annotationLabels {
						baseLabels[k] = v
					}

					group := TargetGroup{
						Targets: gatewayTargets,
						Labels:  baseLabels,
					}
					groups = append(groups, group)
				}
			}
		}
	}

	w.Header().Set("Content-Type", "application/json")
	err = json.NewEncoder(w).Encode(groups)
	if err != nil {
		slog.Error("Failed to encode discovery response", slog.String("error", err.Error()))
	}
}

// matchLabels checks if the route labels match the configured filter labels
func (s *DiscoveryServer) matchLabels(routeLabels map[string]string) bool {
	if len(s.labels) == 0 {
		return true
	}

	for k, v := range s.labels {
		if routeLabels[k] != v {
			return false
		}
	}

	return true
}

// buildTargets creates target URLs from hostnames
func (s *DiscoveryServer) buildTargets(hostnames []v1.Hostname, port string) []string {
	var targets []string
	for _, hostname := range hostnames {
		targets = append(targets, fmt.Sprintf("%s%s", string(hostname), port))
	}
	return targets
}

// extractPathsFromRules extracts all unique paths from HTTPRoute rules
func (s *DiscoveryServer) extractPathsFromRules(rules []v1.HTTPRouteRule) []string {
	pathMap := make(map[string]struct{})

	for _, rule := range rules {
		for _, match := range rule.Matches {
			if match.Path != nil && match.Path.Value != nil {
				pathMap[*match.Path.Value] = struct{}{}
			}
		}
	}

	// If no paths found, default to root path
	if len(pathMap) == 0 {
		return []string{"/"}
	}

	// Convert map to sorted slice
	paths := make([]string, 0, len(pathMap))
	for path := range pathMap {
		paths = append(paths, path)
	}

	return paths
}

// annotationsToLabels converts HTTPRoute annotations to labels with a prefix, filtering by patterns
func (s *DiscoveryServer) annotationsToLabels(annotations map[string]string, prefix string) map[string]string {
	outputLabels := make(map[string]string)
	for k, v := range annotations {
		// Check include pattern
		if s.annotationIncludePattern != nil && !s.annotationIncludePattern.MatchString(k) {
			continue
		}

		// Check exclude pattern
		if s.annotationExcludePattern != nil && s.annotationExcludePattern.MatchString(k) {
			continue
		}

		// Sanitize key: replace invalid label characters with underscores
		sanitizedKey := strings.ReplaceAll(k, "/", "_")
		sanitizedKey = strings.ReplaceAll(sanitizedKey, ".", "_")
		sanitizedKey = strings.ReplaceAll(sanitizedKey, "-", "_")
		outputLabels[prefix+sanitizedKey] = v
	}
	return outputLabels
}
