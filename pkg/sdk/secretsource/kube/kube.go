// Package kube resolves the kubernetes:// sources of Secret documents from Kubernetes Secrets,
// such as the chalkos controller does for a cluster of fleet.chalkos.dev objects, and keeps a
// cluster's secrets store in a Secret. A source kubernetes://<secret>/<key> names the key of a
// Secret in the cluster's namespace, other than one that holds a cluster's keys.
//
// The store is the cluster's plaintext secrets file under the key secrets.json of a Secret of its
// namespace: the one the Cluster's spec.secrets.secretRef names, else <cluster>-secrets, which
// CreateStore makes. Every write moves the file's store version on and fails with
// ErrStoreConflict when the Secret changed since it was read.
package kube

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/chalkos-dev/chalkos/pkg/fleet/v1alpha1"
	"github.com/chalkos-dev/chalkos/pkg/sdk/secretsource"
)

// Scheme is the URI scheme of the sources the Resolver reads.
const Scheme = "kubernetes"

// ErrNoKey is Value's error for a Secret that holds no key the source names.
var ErrNoKey = errors.New("no key")

// ErrClusterKeys is Value's error for a Secret that holds a cluster's keys: a secrets store, of
// StoreType or named by a Cluster of the namespace, and a bootstrap client a Cluster names. A
// source that names one would deliver the keys to a node as config data.
var ErrClusterKeys = errors.New("a kubernetes:// source names no Secret that holds a cluster's keys")

// providerPrefix is the scheme of a provider URI with its "://", as chalkctl reads it.
var providerPrefix = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9+.-]*://`)

// errSyntax is Value's error for a kubernetes:// source that is not kubernetes://<secret>/<key>.
var errSyntax = errors.New("a kubernetes:// source names a Secret and its key: kubernetes://<secret>/<key>")

// Resolver reads the kubernetes:// sources of Secret documents from the Secrets of one namespace.
// It reads each Secret once and is safe for concurrent use.
type Resolver struct {
	ctx       context.Context
	reader    client.Reader
	namespace string

	mu      sync.Mutex
	secrets map[string]*corev1.Secret
	// keys says, for each Secret a Cluster of the namespace names for its keys, which keys it
	// holds; nil until the Clusters are listed.
	keys map[string]string
}

var _ secretsource.Resolver = (*Resolver)(nil)

// New is a Resolver that reads the Secrets of namespace, the cluster's, through r while ctx lasts.
func New(ctx context.Context, r client.Reader, namespace string) *Resolver {
	return &Resolver{ctx: ctx, reader: r, namespace: namespace}
}

// Value is the value of the key uri names, of a Secret of the Resolver's namespace. file is
// unused: a Secret's name means the same wherever it is written. An error of the read wraps the
// API server's, which apierrors.IsNotFound tells for a missing Secret; a missing key wraps
// ErrNoKey, and a Secret that holds a cluster's keys ErrClusterKeys.
func (r *Resolver) Value(uri, _ string) (string, error) {
	name, key, err := parse(uri)
	if err != nil {
		return "", err
	}
	s, err := r.secret(name)
	if err != nil {
		return "", err
	}
	data, ok := s.Data[key]
	if !ok {
		return "", fmt.Errorf("Secret %s/%s has %w %q", r.namespace, name, ErrNoKey, key)
	}
	if !utf8.Valid(data) {
		return "", fmt.Errorf("the value of key %q of Secret %s/%s is not UTF-8 text", key, r.namespace, name)
	}
	return string(data), nil
}

// Placeholder is false: reading a Kubernetes Secret decrypts nothing.
func (*Resolver) Placeholder(string) bool { return false }

// secret reads the Secret name once. It reads none that a Cluster of the namespace names for its
// keys, and refuses a store of a Cluster that names it no more or does not exist yet by its type.
func (r *Resolver) secret(name string) (*corev1.Secret, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s, ok := r.secrets[name]; ok {
		return s, nil
	}
	if r.keys == nil {
		keys, err := r.clusterKeys()
		if err != nil {
			return nil, err
		}
		r.keys = keys
	}
	if what, ok := r.keys[name]; ok {
		return nil, fmt.Errorf("the Secret %s/%s is %s: %w", r.namespace, name, what, ErrClusterKeys)
	}
	var s corev1.Secret
	if err := r.reader.Get(r.ctx, client.ObjectKey{Namespace: r.namespace, Name: name}, &s); err != nil {
		return nil, fmt.Errorf("read Secret %s/%s: %w", r.namespace, name, err)
	}
	if s.Type == StoreType {
		return nil, fmt.Errorf("the Secret %s/%s is a cluster's secrets store, of the type %s: %w", r.namespace, name, StoreType, ErrClusterKeys)
	}
	if r.secrets == nil {
		r.secrets = make(map[string]*corev1.Secret)
	}
	r.secrets[name] = &s
	return &s, nil
}

// clusterKeys lists the Clusters of the namespace and says, for each Secret one names for its keys,
// which keys it holds.
func (r *Resolver) clusterKeys() (map[string]string, error) {
	var clusters v1.ClusterList
	if err := r.reader.List(r.ctx, &clusters, client.InNamespace(r.namespace)); err != nil {
		return nil, fmt.Errorf("list the Clusters of %s, whose secrets stores and bootstrap clients a kubernetes:// source cannot name: %w", r.namespace, err)
	}
	keys := make(map[string]string)
	for i := range clusters.Items {
		c := &clusters.Items[i]
		keys[StoreName(c)] = "the secrets store of the Cluster " + c.Name
		for _, b := range c.Spec.BootstrapClients {
			if b.SecretRef != nil {
				keys[b.SecretRef.Name] = "a bootstrap client of the Cluster " + c.Name
			}
		}
	}
	return keys, nil
}

// parse splits a source kubernetes://<secret>/<key> into the Secret's name and the key.
func parse(uri string) (name, key string, err error) {
	prefix := providerPrefix.FindString(uri)
	if prefix == "" {
		return "", "", errors.New("a Secret source must use a provider URI such as kubernetes://<secret>/<key>")
	}
	if scheme := strings.TrimSuffix(prefix, "://"); !strings.EqualFold(scheme, Scheme) {
		return "", "", fmt.Errorf("unknown secrets provider %q", strings.ToLower(scheme))
	}
	rest := uri[len(prefix):]
	name, key, ok := strings.Cut(rest, "/")
	if !ok || name == "" || key == "" || strings.ContainsAny(key, "/?#") || strings.ContainsAny(name, "?#") {
		return "", "", errSyntax
	}
	return name, key, nil
}
