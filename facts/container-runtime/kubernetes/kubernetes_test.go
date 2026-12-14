// Copyright 2015-2026 Bleemeo
//
// bleemeo.com an infrastructure monitoring solution in the Cloud
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//nolint:goconst
package kubernetes

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bleemeo/glouton/facts"
	"github.com/bleemeo/glouton/facts/container-runtime/containerd"
	"github.com/bleemeo/glouton/facts/container-runtime/docker"
	"github.com/bleemeo/glouton/facts/container-runtime/internal/testutil"
	crTypes "github.com/bleemeo/glouton/facts/container-runtime/types"
	"github.com/bleemeo/glouton/prometheus/model"
	"github.com/bleemeo/glouton/types"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	prometheusModel "github.com/prometheus/common/model"
	admv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apiextv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/version"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/yaml"
)

const (
	testNetworkTCP              = "tcp"
	testAddr172170005           = "172.17.0.5"
	testAddr172170002           = "172.17.0.2"
	testIgnorePort5671          = "glouton.check.ignore.port.5671"
	testIgnorePort4369          = "glouton.check.ignore.port.4369"
	testDockerDefaultWithoutK8s = "docker_default_without_k8s"
	testK8sVersion              = "kubernetes_version"
	testKubeletVersion          = "kubelet_version"
	testGloutonEnable           = "glouton.enable"
	testAnnotationTruE          = "TruE"
	testAnnotationOff           = "off"
	testPodRedisMemcached       = "redis-memcached-56dfc4cbfc-2m2cq"
	testPodDeleteMeOnce         = "delete-me-once-584c74ccf5-hmb77"
	testAnnotationTest          = "test"
	testImagePause              = "k8s.gcr.io/pause:3.2"
	testVersionV1200            = "v1.20.0"
	testAddr10880008            = "10.88.0.8"
	testAnnotationPodIP         = "cni.projectcalico.org/podIP"
	testAnnotationPodIPs        = "cni.projectcalico.org/podIPs"
	testPodRabbitmqLabels       = "rabbitmq-labels-74cfb594d8-cgbzn"
	testAddr1024412066          = "10.244.120.66"
	testAddr1024412066Cidr      = "10.244.120.66/32"
	testAddr1024400005          = "10.244.0.5"
)

var errNotImplemented = errors.New("not implemented")

type mockKubernetesClient struct {
	nodes        corev1.NodeList
	pods         corev1.PodList
	namespaces   corev1.NamespaceList
	pvcs         corev1.PersistentVolumeClaimList
	replicaSets  appsv1.ReplicaSetList
	deployments  appsv1.DeploymentList
	statefulSets appsv1.StatefulSetList
	daemonSets   appsv1.DaemonSetList
	hpas         autoscalingv2.HorizontalPodAutoscalerList
	jobs         batchv1.JobList
	cronJobs     batchv1.CronJobList
	crds         apiextv1.CustomResourceDefinitionList
	mwcs         admv1.MutatingWebhookConfigurationList
	vwcs         admv1.ValidatingWebhookConfigurationList

	// scales lets tests inject scale subresource desired replicas, keyed by "kind/namespace/name".
	scales map[string]int32

	versions struct {
		ClientVersion *version.Info `json:"clientVersion"`
		ServerVersion *version.Info `json:"serverVersion"`
	}
}

func newKubernetesMock(dirname string) (*mockKubernetesClient, error) {
	result := &mockKubernetesClient{}

	data, err := os.ReadFile(filepath.Join(dirname, "nodes.yaml"))
	if err == nil {
		err = yaml.Unmarshal(data, &result.nodes)
		if err != nil {
			return nil, err
		}
	}

	data, err = os.ReadFile(filepath.Join(dirname, "version.yaml"))
	if err == nil {
		err = yaml.Unmarshal(data, &result.versions)
		if err != nil {
			return nil, err
		}
	}

	data, err = os.ReadFile(filepath.Join(dirname, "pods.yaml"))
	if err == nil {
		err = yaml.Unmarshal(data, &result.pods)
		if err != nil {
			return nil, err
		}
	}

	// namespaces.yaml and replicasets.yaml may not be present, don't return an error.
	data, localErr := os.ReadFile(filepath.Join(dirname, "namespaces.yaml"))
	if localErr == nil {
		err = yaml.Unmarshal(data, &result.namespaces)
		if err != nil {
			return nil, err
		}
	}

	data, localErr = os.ReadFile(filepath.Join(dirname, "replicasets.yaml"))
	if localErr == nil {
		err = yaml.Unmarshal(data, &result.replicaSets)
		if err != nil {
			return nil, err
		}
	}

	data, localErr = os.ReadFile(filepath.Join(dirname, "pvcs.yaml"))
	if localErr == nil {
		err = yaml.Unmarshal(data, &result.pvcs)
		if err != nil {
			return nil, err
		}
	}

	data, localErr = os.ReadFile(filepath.Join(dirname, "deployments.yaml"))
	if localErr == nil {
		err = yaml.Unmarshal(data, &result.deployments)
		if err != nil {
			return nil, err
		}
	}

	data, localErr = os.ReadFile(filepath.Join(dirname, "statefulsets.yaml"))
	if localErr == nil {
		err = yaml.Unmarshal(data, &result.statefulSets)
		if err != nil {
			return nil, err
		}
	}

	data, localErr = os.ReadFile(filepath.Join(dirname, "daemonsets.yaml"))
	if localErr == nil {
		err = yaml.Unmarshal(data, &result.daemonSets)
		if err != nil {
			return nil, err
		}
	}

	data, localErr = os.ReadFile(filepath.Join(dirname, "hpas.yaml"))
	if localErr == nil {
		err = yaml.Unmarshal(data, &result.hpas)
		if err != nil {
			return nil, err
		}
	}

	data, localErr = os.ReadFile(filepath.Join(dirname, "jobs.yaml"))
	if localErr == nil {
		err = yaml.Unmarshal(data, &result.jobs)
		if err != nil {
			return nil, err
		}
	}

	data, localErr = os.ReadFile(filepath.Join(dirname, "cronjobs.yaml"))
	if localErr == nil {
		err = yaml.Unmarshal(data, &result.cronJobs)
		if err != nil {
			return nil, err
		}
	}

	return result, err
}

func (k *mockKubernetesClient) GetNode(_ context.Context, nodeName string) (*corev1.Node, error) {
	_ = nodeName

	if len(k.nodes.Items) == 0 {
		return nil, errNotImplemented
	}

	return &k.nodes.Items[0], nil
}

func (k *mockKubernetesClient) GetPODs(_ context.Context, nodeName string) ([]corev1.Pod, error) {
	_ = nodeName

	return k.pods.Items, nil
}

// GetNodes returns all nodes in the cluster.
func (k *mockKubernetesClient) GetNodes(_ context.Context) ([]corev1.Node, error) {
	return k.nodes.Items, nil
}

// GetNamespaces returns all namespaces in the cluster.
func (k *mockKubernetesClient) GetNamespaces(_ context.Context) ([]corev1.Namespace, error) {
	return k.namespaces.Items, nil
}

// GetPVCs returns all PersistentVolumeClaims in the cluster.
func (k *mockKubernetesClient) GetPVCs(_ context.Context) ([]corev1.PersistentVolumeClaim, error) {
	return k.pvcs.Items, nil
}

// GetReplicasets return all replicasets in the cluster.
func (k *mockKubernetesClient) GetReplicasets(_ context.Context) ([]appsv1.ReplicaSet, error) {
	return k.replicaSets.Items, nil
}

// GetDeployments return all deployments in the cluster.
func (k *mockKubernetesClient) GetDeployments(_ context.Context) ([]appsv1.Deployment, error) {
	return k.deployments.Items, nil
}

// GetStatefulSets return all statefulsets in the cluster.
func (k *mockKubernetesClient) GetStatefulSets(_ context.Context) ([]appsv1.StatefulSet, error) {
	return k.statefulSets.Items, nil
}

// GetDaemonSets return all daemonsets in the cluster.
func (k *mockKubernetesClient) GetJobs(_ context.Context) ([]batchv1.Job, error) {
	return k.jobs.Items, nil
}

func (k *mockKubernetesClient) GetCronJobs(_ context.Context) ([]batchv1.CronJob, error) {
	return k.cronJobs.Items, nil
}

func (k *mockKubernetesClient) GetDaemonSets(_ context.Context) ([]appsv1.DaemonSet, error) {
	return k.daemonSets.Items, nil
}

// GetHPAs return all HorizontalPodAutoscalers in the cluster.
func (k *mockKubernetesClient) GetHPAs(_ context.Context) ([]autoscalingv2.HorizontalPodAutoscaler, error) {
	return k.hpas.Items, nil
}

// GetScale returns the desired replicas of the scale subresource. Tests can inject values through
// the scales map (keyed by "resource/namespace/name"); otherwise it falls back to spec.replicas of
// the matching ReplicaSet (mirroring how the scale subresource reflects spec.replicas).
func (k *mockKubernetesClient) GetScale(_ context.Context, gvr schema.GroupVersionResource, namespace, name string) (int32, error) {
	if v, ok := k.scales[gvr.Resource+"/"+namespace+"/"+name]; ok {
		return v, nil
	}

	if gvr.Resource == "replicasets" {
		for _, rs := range k.replicaSets.Items {
			if rs.Name == name && rs.Namespace == namespace {
				if rs.Spec.Replicas != nil {
					return *rs.Spec.Replicas, nil
				}

				return 1, nil
			}
		}
	}

	return 0, errNotImplemented
}

func (k *mockKubernetesClient) GetCRDs(_ context.Context) ([]apiextv1.CustomResourceDefinition, error) {
	return k.crds.Items, nil
}

func (k *mockKubernetesClient) GetWebhookConfigurations(_ context.Context) ([]admv1.MutatingWebhookConfiguration, []admv1.ValidatingWebhookConfiguration, error) {
	return k.mwcs.Items, k.vwcs.Items, nil
}

func (k *mockKubernetesClient) GetServerVersion(_ context.Context) (*version.Info, error) {
	return k.versions.ServerVersion, nil
}

func (k *mockKubernetesClient) IsUsingLocalAPI() bool {
	return true
}

func (k *mockKubernetesClient) Config() *rest.Config {
	return nil
}

func TestKubernetes_Containers(t *testing.T) { //nolint:maintidx
	tests := []struct {
		name          string
		dir           string
		createRuntime func(dirname string, filter facts.ContainerFilter) (crTypes.RuntimeInterface, error)
		wantContainer []facts.FakeContainer
		wantFacts     map[string]string
		filter        facts.ContainerFilter
	}{
		{
			name: "with-docker",
			dir:  "testdata/with-docker-v1.20.0",
			createRuntime: func(dirname string, filter facts.ContainerFilter) (crTypes.RuntimeInterface, error) {
				dockerClient, err := docker.NewDockerMock(dirname)
				if err != nil {
					return nil, err
				}

				return docker.FakeDocker(dockerClient, filter.ContainerIgnored), nil
			},
			wantContainer: []facts.FakeContainer{
				{
					FakeID:              "035094872e87d77cc4a1ed894248c8cd3283457d6885108324f95c74649062f6",
					FakeContainerName:   "k8s_rabbitmq_rabbitmq-labels-74cfb594d8-zfdmb_default_173e7224-1fef-485d-bb72-30d45e46a551_0",
					FakePrimaryAddress:  "172.17.0.6",
					FakeListenAddresses: nil,
					FakeAnnotations: map[string]string{
						testIgnorePort5671: "on",
						testIgnorePort4369: testAnnotationTruE,
					},
					FakePodName:      "rabbitmq-labels-74cfb594d8-zfdmb",
					FakePodNamespace: defaultNamespace,
					FakeHealth:       facts.ContainerNoHealthCheck,
					TestHasPod:       true,
				},
				{
					FakeID:             "35de2017cb16bfd1423d9b9f567f647f687a3fdc0f855fe2535ff81de7adf04f",
					FakeContainerName:  "k8s_rabbitmq_rabbitmq-container-port-66fdd44ccd-pk7rv_default_6d0e2a22-50ab-492f-a303-d477f3d8e3de_0",
					FakePrimaryAddress: testAddr172170002,
					FakeListenAddresses: []facts.ListenAddress{
						{
							Address:       testAddr172170002,
							NetworkFamily: testNetworkTCP,
							Port:          5672,
						},
					},
					FakePodName:      "rabbitmq-container-port-66fdd44ccd-pk7rv",
					FakePodNamespace: defaultNamespace,
					FakeHealth:       facts.ContainerNoHealthCheck,
					TestHasPod:       true,
				},
				{
					FakeID:             "343a08aa54b463ed783a7b847902f70c0fca63f5d1f16f10cb4cee97904b4f84",
					FakeContainerName:  "k8s_a-memcached_redis-memcached-56dfc4cbfc-2m2cq_default_c5bced17-e72c-4668-8329-76fa19cda44e_0",
					FakePrimaryAddress: testAddr172170005,
					FakeAnnotations: map[string]string{
						testGloutonEnable: testAnnotationOff,
					},
					FakeListenAddresses: nil,
					FakePodName:         testPodRedisMemcached,
					FakePodNamespace:    defaultNamespace,
					FakeHealth:          facts.ContainerNoHealthCheck,
					TestIgnored:         true,
					TestHasPod:          true,
				},
				{
					FakeID:             "ffb768523fa85dd12cf0e35d11b764c5df747a243532ef29855137a52a849726",
					FakeContainerName:  "k8s_the-redis_redis-memcached-56dfc4cbfc-2m2cq_default_c5bced17-e72c-4668-8329-76fa19cda44e_0",
					FakePrimaryAddress: testAddr172170005,
					FakeAnnotations: map[string]string{
						testGloutonEnable: testAnnotationOff,
					},
					FakeListenAddresses: []facts.ListenAddress{
						{
							Address:       testAddr172170005,
							Port:          6363,
							NetworkFamily: testNetworkTCP,
						},
					},
					FakePodName:      testPodRedisMemcached,
					FakePodNamespace: defaultNamespace,
					FakeHealth:       facts.ContainerNoHealthCheck,
					TestIgnored:      true,
					TestHasPod:       true,
				},
				{
					FakeID:                 "0518c93817b136b9a06b0c65649cde4901dcb0efdd5fac603cdb8a543bd54d04",
					FakeContainerName:      "k8s_true_delete-me-once-584c74ccf5-hmb77_default_3db6f913-cc23-4e70-9c08-7bdcb73eb8c1_0",
					FakeStoppedAndReplaced: true,
					FakePodName:            testPodDeleteMeOnce,
					FakePodNamespace:       defaultNamespace,
					FakeHealth:             facts.ContainerNoHealthCheck,
					TestHasPod:             true,
					TestIgnored:            true,
				},
				{
					FakeID:                 "967b51dffe07684eeaa6dd8c93a572eb1562e9ac5d0ea020498fd4a6df0e59e4",
					FakeContainerName:      "k8s_true_delete-me-once-584c74ccf5-hmb77_default_3db6f913-cc23-4e70-9c08-7bdcb73eb8c1_1",
					FakeStoppedAndReplaced: false,
					FakePodName:            testPodDeleteMeOnce,
					FakePodNamespace:       defaultNamespace,
					FakeHealth:             facts.ContainerNoHealthCheck,
					TestHasPod:             true,
				},
				{
					FakeID:            "5caa874de6b37554139e2a05fced71488b823256e0691b968b69679115407cb3",
					FakeContainerName: testDockerDefaultWithoutK8s,
					FakeLabels: map[string]string{
						testAnnotationTest: "42",
					},
					FakePrimaryAddress:  "172.17.0.8",
					FakeListenAddresses: nil,
					FakeHealth:          facts.ContainerNoHealthCheck,
					TestHasPod:          false,
				},
				{
					FakeID:            "403c412037a8ce9efb91f9ddcc91e522146df3b01aa42a6b928987ecc36e8cf0",
					FakeContainerName: "k8s_POD_rabbitmq-labels-74cfb594d8-zfdmb_default_173e7224-1fef-485d-bb72-30d45e46a551_0",
					FakeImageName:     testImagePause,
					FakeHealth:        facts.ContainerNoHealthCheck,
					TestIgnored:       true,
					TestHasPod:        true,
				},
				{
					FakeID:            "f7c72cd6533b6a873e8c0bec3c612216afb48777a6fe437421470b8a9aec6867",
					FakeContainerName: "k8s_POD_redis-memcached-56dfc4cbfc-2m2cq_default_c5bced17-e72c-4668-8329-76fa19cda44e_0",
					FakeHealth:        facts.ContainerNoHealthCheck,
					TestIgnored:       true,
					TestHasPod:        true,
				},
			},
			wantFacts: map[string]string{
				testK8sVersion:     testVersionV1200,
				testKubeletVersion: testVersionV1200,
			},
		},
		{
			name: "with-docker-labels-stripped",
			dir:  "testdata/with-docker-v1.20.0",
			createRuntime: func(dirname string, filter facts.ContainerFilter) (crTypes.RuntimeInterface, error) {
				dockerClient, err := docker.NewDockerMock(dirname)
				if err != nil {
					return nil, err
				}

				for i := range dockerClient.Containers {
					dockerClient.Containers[i].Config.Labels = nil
				}

				return docker.FakeDocker(dockerClient, filter.ContainerIgnored), nil
			},
			wantContainer: []facts.FakeContainer{
				{
					FakeID:              "035094872e87d77cc4a1ed894248c8cd3283457d6885108324f95c74649062f6",
					FakeContainerName:   "k8s_rabbitmq_rabbitmq-labels-74cfb594d8-zfdmb_default_173e7224-1fef-485d-bb72-30d45e46a551_0",
					FakePrimaryAddress:  "172.17.0.6",
					FakeListenAddresses: nil,
					FakeAnnotations: map[string]string{
						testIgnorePort5671: "on",
						testIgnorePort4369: testAnnotationTruE,
					},
					FakePodName:      "rabbitmq-labels-74cfb594d8-zfdmb",
					FakePodNamespace: defaultNamespace,
					FakeHealth:       facts.ContainerNoHealthCheck,
					TestHasPod:       true,
				},
				{
					FakeID:             "35de2017cb16bfd1423d9b9f567f647f687a3fdc0f855fe2535ff81de7adf04f",
					FakeContainerName:  "k8s_rabbitmq_rabbitmq-container-port-66fdd44ccd-pk7rv_default_6d0e2a22-50ab-492f-a303-d477f3d8e3de_0",
					FakePrimaryAddress: testAddr172170002,
					FakeListenAddresses: []facts.ListenAddress{
						{
							Address:       testAddr172170002,
							NetworkFamily: testNetworkTCP,
							Port:          5672,
						},
					},
					FakePodName:      "rabbitmq-container-port-66fdd44ccd-pk7rv",
					FakePodNamespace: defaultNamespace,
					FakeHealth:       facts.ContainerNoHealthCheck,
					TestHasPod:       true,
				},
				{
					FakeID:             "343a08aa54b463ed783a7b847902f70c0fca63f5d1f16f10cb4cee97904b4f84",
					FakeContainerName:  "k8s_a-memcached_redis-memcached-56dfc4cbfc-2m2cq_default_c5bced17-e72c-4668-8329-76fa19cda44e_0",
					FakePrimaryAddress: testAddr172170005,
					FakeAnnotations: map[string]string{
						testGloutonEnable: testAnnotationOff,
					},
					FakeListenAddresses: nil,
					FakePodName:         testPodRedisMemcached,
					FakePodNamespace:    defaultNamespace,
					FakeHealth:          facts.ContainerNoHealthCheck,
					TestIgnored:         true,
					TestHasPod:          true,
				},
				{
					FakeID:             "ffb768523fa85dd12cf0e35d11b764c5df747a243532ef29855137a52a849726",
					FakeContainerName:  "k8s_the-redis_redis-memcached-56dfc4cbfc-2m2cq_default_c5bced17-e72c-4668-8329-76fa19cda44e_0",
					FakePrimaryAddress: testAddr172170005,
					FakeAnnotations: map[string]string{
						testGloutonEnable: testAnnotationOff,
					},
					FakeListenAddresses: []facts.ListenAddress{
						{
							Address:       testAddr172170005,
							Port:          6363,
							NetworkFamily: testNetworkTCP,
						},
					},
					FakePodName:      testPodRedisMemcached,
					FakePodNamespace: defaultNamespace,
					FakeHealth:       facts.ContainerNoHealthCheck,
					TestIgnored:      true,
					TestHasPod:       true,
				},
				{
					FakeID:                 "0518c93817b136b9a06b0c65649cde4901dcb0efdd5fac603cdb8a543bd54d04",
					FakeContainerName:      "k8s_true_delete-me-once-584c74ccf5-hmb77_default_3db6f913-cc23-4e70-9c08-7bdcb73eb8c1_0",
					FakeStoppedAndReplaced: true,
					FakePodName:            testPodDeleteMeOnce,
					FakePodNamespace:       defaultNamespace,
					FakeHealth:             facts.ContainerNoHealthCheck,
					TestHasPod:             true,
					TestIgnored:            true,
				},
				{
					FakeID:                 "967b51dffe07684eeaa6dd8c93a572eb1562e9ac5d0ea020498fd4a6df0e59e4",
					FakeContainerName:      "k8s_true_delete-me-once-584c74ccf5-hmb77_default_3db6f913-cc23-4e70-9c08-7bdcb73eb8c1_1",
					FakeStoppedAndReplaced: false,
					FakePodName:            testPodDeleteMeOnce,
					FakePodNamespace:       defaultNamespace,
					FakeHealth:             facts.ContainerNoHealthCheck,
					TestHasPod:             true,
				},
				{
					FakeID:              "5caa874de6b37554139e2a05fced71488b823256e0691b968b69679115407cb3",
					FakeContainerName:   testDockerDefaultWithoutK8s,
					FakePrimaryAddress:  "172.17.0.8",
					FakeListenAddresses: nil,
					FakeHealth:          facts.ContainerNoHealthCheck,
					TestHasPod:          false,
				},
				{
					FakeID:            "403c412037a8ce9efb91f9ddcc91e522146df3b01aa42a6b928987ecc36e8cf0",
					FakeContainerName: "k8s_POD_rabbitmq-labels-74cfb594d8-zfdmb_default_173e7224-1fef-485d-bb72-30d45e46a551_0",
					FakeImageName:     testImagePause,
					FakeHealth:        facts.ContainerNoHealthCheck,
					TestIgnored:       false, // Exclusion of POD container require labels on Docker
					TestHasPod:        false, // without labels, we don't known this a POD
				},
				{
					FakeID:            "f7c72cd6533b6a873e8c0bec3c612216afb48777a6fe437421470b8a9aec6867",
					FakeContainerName: "k8s_POD_redis-memcached-56dfc4cbfc-2m2cq_default_c5bced17-e72c-4668-8329-76fa19cda44e_0",
					FakeHealth:        facts.ContainerNoHealthCheck,
					TestIgnored:       false, // Exclusion of POD container require labels on Docker
					TestHasPod:        false, // without labels, we don't known this a POD
				},
			},
			wantFacts: map[string]string{
				testK8sVersion:     testVersionV1200,
				testKubeletVersion: testVersionV1200,
			},
		},
		{
			name: "In virtualbox",
			dir:  "testdata/with-docker-in-vbox-v1.18.0",
			createRuntime: func(dirname string, filter facts.ContainerFilter) (crTypes.RuntimeInterface, error) {
				dockerClient, err := docker.NewDockerMock(dirname)
				if err != nil {
					return nil, err
				}

				return docker.FakeDocker(dockerClient, filter.ContainerIgnored), nil
			},
			wantContainer: []facts.FakeContainer{
				{
					FakeID:              "f51d48c545596c5e082f6a389b35a0118f4e8747082bdc8f6c8a59ec5b8aaeb7",
					FakeContainerName:   "k8s_rabbitmq_rabbitmq-labels-7fbb75dcd7-h6t28_default_f071e8b4-0b84-4d02-bdb7-60a817874385_0",
					FakePrimaryAddress:  "10.88.0.6",
					FakeListenAddresses: nil,
					FakeAnnotations: map[string]string{
						testIgnorePort5671: "on",
						testIgnorePort4369: testAnnotationTruE,
					},
					FakePodName:      "rabbitmq-labels-7fbb75dcd7-h6t28",
					FakePodNamespace: defaultNamespace,
					FakeHealth:       facts.ContainerNoHealthCheck,
					TestHasPod:       true,
				},
				{
					FakeID:             "8621fe83ccb9ad96da3b250d138c165d69ad3754053a61e99c980f4ce0dbc897",
					FakeContainerName:  "k8s_rabbitmq_rabbitmq-container-port-68c84fdd9-w5cdk_default_22b46f0b-ce48-4c0a-a70e-8b4596ef83fc_0",
					FakePrimaryAddress: "10.88.0.4",
					FakeListenAddresses: []facts.ListenAddress{
						{
							Address:       "10.88.0.4",
							NetworkFamily: testNetworkTCP,
							Port:          5672,
						},
					},
					FakePodName:      "rabbitmq-container-port-68c84fdd9-w5cdk",
					FakePodNamespace: defaultNamespace,
					FakeHealth:       facts.ContainerNoHealthCheck,
					TestHasPod:       true,
				},
				{
					FakeID:             "d4a8b68f5f47a7388598e924981ac88d1489abbc8e4175bf4a5fd0f8ce02718a",
					FakeContainerName:  "k8s_a-memcached_redis-memcached-78f799c9c8-2gzks_default_f62b1b74-686e-43ae-9cf6-342b5bdbbda6_0",
					FakePrimaryAddress: testAddr10880008,
					FakeAnnotations: map[string]string{
						testGloutonEnable: testAnnotationOff,
					},
					FakeListenAddresses: nil,
					FakePodName:         "redis-memcached-78f799c9c8-2gzks",
					FakePodNamespace:    defaultNamespace,
					FakeHealth:          facts.ContainerNoHealthCheck,
					TestIgnored:         true,
					TestHasPod:          true,
				},
				{
					FakeID:             "d04d3b4d7eec381acd22ec697a066b8be0525089e6ebdf2b15529aa1f796e910",
					FakeContainerName:  "k8s_the-redis_redis-memcached-78f799c9c8-2gzks_default_f62b1b74-686e-43ae-9cf6-342b5bdbbda6_0",
					FakePrimaryAddress: testAddr10880008,
					FakeAnnotations: map[string]string{
						testGloutonEnable: testAnnotationOff,
					},
					FakeListenAddresses: []facts.ListenAddress{
						{
							Address:       testAddr10880008,
							Port:          6363,
							NetworkFamily: testNetworkTCP,
						},
					},
					FakePodName:      "redis-memcached-78f799c9c8-2gzks",
					FakePodNamespace: defaultNamespace,
					FakeHealth:       facts.ContainerNoHealthCheck,
					TestIgnored:      true,
					TestHasPod:       true,
				},
				{
					FakeID:                 "5dbe9891d1476b866897f90f3bf51f2e12f9484c431c3b8690936b0f7f0c7d97",
					FakeContainerName:      "k8s_true_delete-me-once-69c996b98d-rp9fl_default_f2d62dbb-708e-41b1-8ccc-7ed7ebed0326_0",
					FakeStoppedAndReplaced: true,
					FakePodName:            "delete-me-once-69c996b98d-rp9fl",
					FakePodNamespace:       defaultNamespace,
					FakeHealth:             facts.ContainerNoHealthCheck,
					TestHasPod:             true,
					TestIgnored:            true,
				},
				{
					FakeID:                 "40a2d7f07a4213e67c9039c17d359014476a2020296ebc5e1b47c4d4b4224610",
					FakeContainerName:      "k8s_true_delete-me-once-69c996b98d-rp9fl_default_f2d62dbb-708e-41b1-8ccc-7ed7ebed0326_1",
					FakeStoppedAndReplaced: false,
					FakePodName:            "delete-me-once-69c996b98d-rp9fl",
					FakePodNamespace:       defaultNamespace,
					FakeHealth:             facts.ContainerNoHealthCheck,
					TestHasPod:             true,
				},
				{
					FakeID:            "57383e9932591a13a201645eecd736e8308082eec945c8c774afc8b2b22872af",
					FakeContainerName: testDockerDefaultWithoutK8s,
					FakeLabels: map[string]string{
						testAnnotationTest: "42",
					},
					FakePrimaryAddress:  testAddr172170002,
					FakeListenAddresses: nil,
					FakeHealth:          facts.ContainerNoHealthCheck,
					TestHasPod:          false,
				},
				{
					FakeID:            "9df176973888d8344f4da54cb87058ee88d6048558f447b3dee05a735d367d9e",
					FakeContainerName: "k8s_POD_rabbitmq-labels-7fbb75dcd7-h6t28_default_f071e8b4-0b84-4d02-bdb7-60a817874385_0",
					FakeHealth:        facts.ContainerNoHealthCheck,
					TestIgnored:       true,
					TestHasPod:        true,
				},
				{
					FakeID:            "564a21c5ed276140188d8e0726ba2c02996229c234a0aaf25cb6ddae84776608",
					FakeContainerName: "k8s_POD_redis-memcached-78f799c9c8-2gzks_default_f62b1b74-686e-43ae-9cf6-342b5bdbbda6_0",
					FakeHealth:        facts.ContainerNoHealthCheck,
					TestIgnored:       true,
					TestHasPod:        true,
				},
			},
			wantFacts: map[string]string{
				testK8sVersion:     "v1.18.0",
				testKubeletVersion: "v1.18.0",
			},
		},
		{
			name: "with-containerd",
			dir:  "testdata/containerd-in-vbox-v1.19.0",
			createRuntime: func(dirname string, filter facts.ContainerFilter) (crTypes.RuntimeInterface, error) {
				client, err := containerd.NewMockFromFile(filepath.Join(dirname, "containerd.json"))
				if err != nil {
					return nil, err
				}

				return containerd.FakeContainerd(client, filter.ContainerIgnored), nil
			},
			wantContainer: []facts.FakeContainer{
				{
					FakeID:             "k8s.io/e00f87ac94cffd0bf7e79c2605e97ed2df3ad3bc65b3abfafbc7df57a218f6d9",
					FakeContainerName:  "k8s_rabbitmq_rabbitmq-labels-74cfb594d8-cgbzn_default",
					FakePrimaryAddress: "10.244.120.67",
					FakeAnnotations: map[string]string{
						testAnnotationPodIP:  "10.244.120.67/32",
						testAnnotationPodIPs: "10.244.120.67/32",
						testIgnorePort5671:   "on",
						testIgnorePort4369:   "TruE",
					},
					FakePodName:      testPodRabbitmqLabels,
					FakePodNamespace: defaultNamespace,
					FakeHealth:       facts.ContainerNoHealthCheck,
					TestHasPod:       true,
				},
				{
					FakeID:             "k8s.io/fd5a2a65a67f64ff30969e09037b3918bc5bc3bdd82f56758ebc440d76849d22",
					FakeContainerName:  "k8s_rabbitmq_rabbitmq-container-port-66fdd44ccd-7hsqr_default",
					FakePrimaryAddress: "10.244.120.69",
					FakeListenAddresses: []facts.ListenAddress{
						{
							Address:       "10.244.120.69",
							NetworkFamily: testNetworkTCP,
							Port:          5672,
						},
					},
					FakePodName:      "rabbitmq-container-port-66fdd44ccd-7hsqr",
					FakePodNamespace: defaultNamespace,
					FakeHealth:       facts.ContainerNoHealthCheck,
					TestHasPod:       true,
				},
				{
					FakeID:             "k8s.io/c901b6d5396a9a6eaf5699bfef5543f0279aa4e0e9548910013d9da6c04ec6b3",
					FakeContainerName:  "k8s_a-memcached_redis-memcached-56dfc4cbfc-5qnh2_default",
					FakePrimaryAddress: testAddr1024412066,
					FakeAnnotations: map[string]string{
						testAnnotationPodIP:  testAddr1024412066Cidr,
						testAnnotationPodIPs: testAddr1024412066Cidr,
						testGloutonEnable:    "off",
					},
					FakePodName:      "redis-memcached-56dfc4cbfc-5qnh2",
					FakePodNamespace: defaultNamespace,
					FakeHealth:       facts.ContainerNoHealthCheck,
					TestIgnored:      true,
					TestHasPod:       true,
				},
				{
					FakeID:             "k8s.io/d053d875c398a5c0bb1fe5bb7505c997c1b332c473f36096a2f4979a8a1dffc7",
					FakeContainerName:  "k8s_the-redis_redis-memcached-56dfc4cbfc-5qnh2_default",
					FakePrimaryAddress: testAddr1024412066,
					FakeAnnotations: map[string]string{
						testAnnotationPodIP:  testAddr1024412066Cidr,
						testAnnotationPodIPs: testAddr1024412066Cidr,
						testGloutonEnable:    "off",
					},
					FakeListenAddresses: []facts.ListenAddress{
						{
							Address:       testAddr1024412066,
							Port:          6363,
							NetworkFamily: testNetworkTCP,
						},
					},
					FakePodName:      "redis-memcached-56dfc4cbfc-5qnh2",
					FakePodNamespace: defaultNamespace,
					FakeHealth:       facts.ContainerNoHealthCheck,
					TestIgnored:      true,
					TestHasPod:       true,
				},
				{
					FakeID:                 "k8s.io/12ff76c454b4b7d16c41c951c296df261d9d9f2c5f375908256e1fc2dbe195e9",
					FakeContainerName:      "k8s_true_delete-me-once-584c74ccf5-4278c_default",
					FakeStoppedAndReplaced: false,
					FakePodName:            "delete-me-once-584c74ccf5-4278c",
					FakePodNamespace:       defaultNamespace,
					FakeHealth:             facts.ContainerNoHealthCheck,
					TestHasPod:             true,
				},
				{
					FakeID:            "default/docker_default_without_k8s",
					FakeContainerName: testDockerDefaultWithoutK8s,
					FakeLabels: map[string]string{
						testAnnotationTest:                       "42",
						"io.containerd.image.config.stop-signal": "SIGTERM",
					},
					FakePrimaryAddress: "",
					FakeImageName:      "docker.io/library/redis:latest",
					FakeImageID:        "sha256:0f724af268d0d3f5fb1d6b33fc22127ba5cbca2d58523b286ed3122db0dc5381",
					FakeHealth:         facts.ContainerNoHealthCheck,
					TestHasPod:         false,
				},
				{
					FakeID:            "k8s.io/fae6537013bc47cace5de8883c72a57e4c0a02f33680e9ed0f714c62b8c27b31",
					FakeContainerName: "k8s_POD_rabbitmq-labels-74cfb594d8-cgbzn_default",
					FakeImageName:     testImagePause,
					FakeHealth:        facts.ContainerNoHealthCheck,
					TestIgnored:       true,
					TestHasPod:        true,
				},
				{
					FakeID:            "k8s.io/d3b4beb5ce3c53d08eacf7242f65311d5ac197040f5e75882982f5b6d12d34ba",
					FakeContainerName: "k8s_POD_redis-memcached-56dfc4cbfc-5qnh2_default",
					FakeHealth:        facts.ContainerNoHealthCheck,
					TestIgnored:       true,
					TestHasPod:        true,
				},
			},
			wantFacts: map[string]string{
				testK8sVersion:     "v1.19.0",
				testKubeletVersion: "v1.19.0",
			},
		},
		{
			name: "containerd-minikube-v1.29.0",
			dir:  "testdata/containerd-in-qemu-arm-minikube-v1.29.0",
			createRuntime: func(dirname string, filter facts.ContainerFilter) (crTypes.RuntimeInterface, error) {
				client, err := containerd.NewMockFromFile(filepath.Join(dirname, "containerd.json"))
				if err != nil {
					return nil, err
				}

				return containerd.FakeContainerd(client, filter.ContainerIgnored), nil
			},
			wantContainer: []facts.FakeContainer{
				{
					FakeID:             "k8s.io/e3bf87b4f9dfdb0130ed130ed2010b98862017476acae4027684cccf081460ad",
					FakeContainerName:  "k8s_rabbitmq_rabbitmq-labels-dd85c8cf9-lcfdt_default",
					FakePrimaryAddress: "10.244.0.3",
					FakeAnnotations: map[string]string{
						testIgnorePort5671: "on",
						testIgnorePort4369: testAnnotationTruE,
					},
					FakePodName:      "rabbitmq-labels-dd85c8cf9-lcfdt",
					FakePodNamespace: defaultNamespace,
					FakeHealth:       facts.ContainerNoHealthCheck,
					TestHasPod:       true,
				},
				{
					FakeID:             "k8s.io/c8c3d79eb703c5c91b0de56c2b8b6463caa751960598a6389f234584e28b3b67",
					FakeContainerName:  "k8s_rabbitmq_rabbitmq-container-port-5787c86cff-w6tln_default",
					FakePrimaryAddress: "10.244.0.4",
					FakeListenAddresses: []facts.ListenAddress{
						{
							Address:       "10.244.0.4",
							NetworkFamily: testNetworkTCP,
							Port:          5672,
						},
					},
					FakePodName:      "rabbitmq-container-port-5787c86cff-w6tln",
					FakePodNamespace: defaultNamespace,
					FakeHealth:       facts.ContainerNoHealthCheck,
					TestHasPod:       true,
				},
				{
					FakeID:             "k8s.io/41a41b52ad10fc6fb0acbc6e5cfce28fdf47bd466cb84d0118add1871dedb42c",
					FakeContainerName:  "k8s_a-memcached_redis-memcached-78d6bb89c6-9v2hn_default",
					FakePrimaryAddress: testAddr1024400005,
					FakeAnnotations: map[string]string{
						testGloutonEnable: testAnnotationOff,
					},
					FakePodName:      "redis-memcached-78d6bb89c6-9v2hn",
					FakePodNamespace: defaultNamespace,
					FakeHealth:       facts.ContainerNoHealthCheck,
					TestIgnored:      true,
					TestHasPod:       true,
				},
				{
					FakeID:             "k8s.io/43c62a41b6394cc7df2f53312756670fcbb71f4de9fa07aa3935a63898e016c5",
					FakeContainerName:  "k8s_the-redis_redis-memcached-78d6bb89c6-9v2hn_default",
					FakePrimaryAddress: testAddr1024400005,
					FakeAnnotations: map[string]string{
						testGloutonEnable: testAnnotationOff,
					},
					FakeListenAddresses: []facts.ListenAddress{
						{
							Address:       testAddr1024400005,
							Port:          6363,
							NetworkFamily: testNetworkTCP,
						},
					},
					FakePodName:      "redis-memcached-78d6bb89c6-9v2hn",
					FakePodNamespace: defaultNamespace,
					FakeHealth:       facts.ContainerNoHealthCheck,
					TestIgnored:      true,
					TestHasPod:       true,
				},
				{
					FakeID:                 "k8s.io/723d373792322b3bc352c4363e50033d7b9ea43b4a4ac22be69f62f62a23d61b",
					FakeContainerName:      "k8s_true_delete-me-once-7756f7d5fb-xb2jb_default",
					FakeStoppedAndReplaced: false,
					FakePodName:            "delete-me-once-7756f7d5fb-xb2jb",
					FakePodNamespace:       defaultNamespace,
					FakeHealth:             facts.ContainerNoHealthCheck,
					TestHasPod:             true,
				},
				{
					FakeID:            "default/docker_default_without_k8s",
					FakeContainerName: testDockerDefaultWithoutK8s,
					FakeLabels: map[string]string{
						testAnnotationTest:                       "42",
						"io.containerd.image.config.stop-signal": "SIGTERM",
					},
					FakePrimaryAddress: "",
					FakeImageName:      "docker.io/library/redis:latest",
					FakeImageID:        "sha256:f47a4234a90715919a0ee91ea2ea51457fe059c94b79f9cac095b61f5fcb8ac9",
					FakeHealth:         facts.ContainerNoHealthCheck,
					TestHasPod:         false,
				},
				{
					FakeID:            "k8s.io/256bfabed554cfd799eba50d71e33b723cf16f2824998257367f335bd42dd937",
					FakeContainerName: "k8s_POD_rabbitmq-labels-dd85c8cf9-lcfdt_default",
					FakeImageName:     "registry.k8s.io/pause:3.9",
					FakeHealth:        facts.ContainerNoHealthCheck,
					TestIgnored:       true,
					TestHasPod:        true,
				},
				{
					FakeID:            "k8s.io/352b173c4db10eb39d224fa7456693776123640dae51d7944ff6fa34e224cb46",
					FakeContainerName: "k8s_POD_redis-memcached-78d6bb89c6-9v2hn_default",
					FakeHealth:        facts.ContainerNoHealthCheck,
					TestIgnored:       true,
					TestHasPod:        true,
				},
			},
			wantFacts: map[string]string{
				testK8sVersion:     "v1.26.1",
				testKubeletVersion: "v1.26.1",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockClient, err := newKubernetesMock(tt.dir)
			if err != nil {
				t.Error(err)

				return
			}

			runtime, err := tt.createRuntime(tt.dir, tt.filter)
			if err != nil {
				t.Error(err)

				return
			}

			k := &Kubernetes{
				Runtime:  runtime,
				NodeName: "minikube",
				openConnection: func(_ context.Context, _ string, _ string) (kubeClient, error) {
					return mockClient, nil
				},
				IsContainerIgnored: facts.ContainerFilter{}.ContainerIgnored,
			}

			containers, err := k.Containers(t.Context(), 0, true)
			if err != nil {
				t.Error(err)
			}

			containersWithoutExclude, err := k.Containers(t.Context(), 0, false)
			if err != nil {
				t.Error(err)
			}

			gotMap, err := testutil.ContainersToMap(containers)
			if err != nil {
				t.Error(err)
			}

			gotWithoutExcludeMap, err := testutil.ContainersToMap(containersWithoutExclude)
			if err != nil {
				t.Error(err)
			}

			for _, want := range tt.wantContainer {
				got := gotMap[want.ID()]
				if got == nil {
					t.Errorf("Kubernetes.Containers() don't have container %v", want.ID())

					continue
				}

				if diff := want.Diff(t.Context(), got); diff != "" {
					t.Errorf("Kubernetes.Containers()[%v]: %s", want.ID(), diff)
				}

				got, ok := k.CachedContainer(want.ID())
				if !ok {
					t.Errorf("CachedContainer() don't have container %v", want.ID())
				} else if diff := want.Diff(t.Context(), got); diff != "" {
					t.Errorf("CachedContainer(%s): %s", want.ID(), diff)
				}

				if want.TestIgnored {
					_, ok := gotWithoutExcludeMap[want.FakeID]
					if ok {
						t.Errorf("container %s is listed by Containers()", want.FakeID)
					}

					if !tt.filter.ContainerIgnored(got) {
						t.Errorf("ContainerIgnored(%s) = false, want true", want.FakeID)
					}
				} else {
					_, ok := gotWithoutExcludeMap[want.FakeID]
					if !ok {
						t.Errorf("container %s is not listed by Containers()", want.FakeID)
					}
				}

				gotWrapper, ok := got.(wrappedContainer)

				switch {
				case !ok && want.TestHasPod:
					t.Errorf("got isn't a wrappedContainer, but it must be associated to a POD")
				case ok && want.TestHasPod && gotWrapper.pod.Name == "":
					t.Errorf("got is a wrappedContainer but POD is empty, want a POD")
				case ok && !want.TestHasPod && gotWrapper.pod.Name != "":
					t.Errorf("got is a wrappedContainer with a POD is empty, want no POD")
				}
			}

			facts := k.RuntimeFact(t.Context(), nil)

			// Add facts coming from container runtime. We only test that those facts
			// are passed as-is.
			want := k.Runtime.RuntimeFact(t.Context(), nil)
			maps.Copy(want, tt.wantFacts)

			if diff := cmp.Diff(want, facts); diff != "" {
				t.Errorf("facts:\n%s", diff)
			}
		})
	}
}

// fakePodRuntime is a crTypes.RuntimeInterface stub returning one container, used to drive
// Kubernetes.EnumerateContainers without a runtime mock. Only the methods it needs are implemented;
// everything else panics so a future caller can't silently depend on unimplemented behavior.
type fakePodRuntime struct {
	container facts.Container
}

func (f fakePodRuntime) EnumerateContainers(context.Context, time.Duration, bool) ([]facts.Container, bool, bool, error) {
	return []facts.Container{f.container}, true, true, nil
}

func (f fakePodRuntime) Containers(ctx context.Context, maxAge time.Duration, includeIgnored bool) ([]facts.Container, error) {
	containers, _, _, err := f.EnumerateContainers(ctx, maxAge, includeIgnored)

	return containers, err
}

func (f fakePodRuntime) LastUpdate() time.Time                          { return time.Now() }
func (f fakePodRuntime) CachedContainer(string) (facts.Container, bool) { panic("not implemented") }
func (f fakePodRuntime) ContainerLastKill(string) time.Time             { panic("not implemented") }
func (f fakePodRuntime) ContainerLastDelete(string) time.Time           { panic("not implemented") }
func (f fakePodRuntime) ContainerByNameLastDelete(string) time.Time     { panic("not implemented") }
func (f fakePodRuntime) ContainerTerminationGracePeriod(string) time.Duration {
	panic("not implemented")
}
func (f fakePodRuntime) ContainerExists(string) bool           { panic("not implemented") }
func (f fakePodRuntime) Events() <-chan facts.ContainerEvent   { panic("not implemented") }
func (f fakePodRuntime) IsRuntimeRunning(context.Context) bool { panic("not implemented") }
func (f fakePodRuntime) Run(context.Context) error             { panic("not implemented") }

func (f fakePodRuntime) Exec(context.Context, string, []string) ([]byte, error) {
	panic("not implemented")
}

func (f fakePodRuntime) ProcessWithCache() facts.ContainerRuntimeProcessQuerier {
	panic("not implemented")
}

func (f fakePodRuntime) RuntimeFact(context.Context, map[string]string) map[string]string {
	panic("not implemented")
}

func (f fakePodRuntime) Metrics(context.Context, time.Time) ([]types.MetricPoint, error) {
	panic("not implemented")
}

func (f fakePodRuntime) MetricsMinute(context.Context, time.Time) ([]types.MetricPoint, error) {
	panic("not implemented")
}

func (f fakePodRuntime) DiagnosticArchive(context.Context, types.ArchiveWriter) error {
	panic("not implemented")
}

var errPODListFailed = errors.New("POD listing failed")

// failingPODsClient is a kubeClient whose POD listing fails; everything else delegates to the embedded mock.
type failingPODsClient struct {
	kubeClient
}

func (failingPODsClient) GetPODs(context.Context, string) ([]corev1.Pod, error) {
	return nil, errPODListFailed
}

// TestEnumerateContainersPODResolution checks when an unresolved POD reference turns mayForgetAbsent false.
// It matters because the container is kept in the list, but its enable/ignore rules resolve through the
// POD's annotations, so on an otherwise-disabled fleet gated by glouton.enable annotations it is dropped
// from the list instead: absent from a list still safe to forget from, it looks destroyed to callers that
// act irreversibly on that, and they forget its persisted log read offset for good.
//
// Only a POD listing that actually failed counts. A listing that succeeded is authoritative, so a POD it
// doesn't have really is gone, along with the container referencing it -- and those leftovers linger on a
// node with POD churn, where treating them the same way would keep the offset-forget path disabled for good.
func TestEnumerateContainersPODResolution(t *testing.T) {
	mockClient, err := newKubernetesMock("testdata/with-docker-v1.20.0")
	if err != nil {
		t.Fatal(err)
	}

	pods, err := mockClient.GetPODs(t.Context(), "minikube")
	if err != nil {
		t.Fatal(err)
	}

	if len(pods) == 0 {
		t.Fatal("no POD in testdata, this test needs at least one")
	}

	knownPodUID := string(pods[0].UID)

	const unknownPodUID = "5c2b8b1a-0000-0000-0000-nosuchpoduid"

	testCases := []struct {
		name          string
		podUID        string
		failPODs      bool
		filter        facts.ContainerFilter
		wantMayForget bool
		wantListed    bool
	}{
		{
			name:          "POD resolves",
			podUID:        knownPodUID,
			wantMayForget: true,
			wantListed:    true,
		},
		{
			// The POD listing worked and simply doesn't have this POD: it was deleted (a finished Job's,
			// say) and the container referencing it is a leftover kubelet has yet to reclaim. Genuinely
			// gone, so callers may act on its absence.
			name:          "POD deleted, listing succeeded",
			podUID:        unknownPodUID,
			wantMayForget: true,
			wantListed:    true,
		},
		{
			// Same leftover, under annotation gating: it does leave the list, and that is correct here.
			name:          "POD deleted, and enable comes from annotations",
			podUID:        unknownPodUID,
			filter:        facts.ContainerFilter{DisabledByDefault: true},
			wantMayForget: true,
			wantListed:    false,
		},
		{
			// The POD listing failed, so nothing can be concluded about this container's POD.
			name:          "POD listing failed",
			podUID:        unknownPodUID,
			failPODs:      true,
			wantMayForget: false,
			wantListed:    true,
		},
		{
			// The reported failure mode: the listing failed, so the annotations that would enable this
			// container are unavailable and it silently leaves the list. Must not read as safe to forget.
			name:          "POD listing failed, and enable comes from annotations",
			podUID:        unknownPodUID,
			failPODs:      true,
			filter:        facts.ContainerFilter{DisabledByDefault: true},
			wantMayForget: false,
			wantListed:    false,
		},
		{
			// A container that never claimed a POD needs none to be classified, so its own absence from
			// the POD listing says nothing about whether an absent container may be forgotten.
			name:          "container has no POD",
			podUID:        "",
			wantMayForget: true,
			wantListed:    true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			labels := map[string]string{}
			if tc.podUID != "" {
				labels["io.kubernetes.pod.uid"] = tc.podUID
			}

			container := facts.FakeContainer{
				FakeID:            "cid-1",
				FakeContainerName: "k8s_app_some-pod_default",
				FakeState:         facts.ContainerRunning,
				FakeLabels:        labels,
			}

			var client kubeClient = mockClient
			if tc.failPODs {
				client = failingPODsClient{kubeClient: mockClient}
			}

			k := &Kubernetes{
				Runtime:  fakePodRuntime{container: container},
				NodeName: "minikube",
				openConnection: func(_ context.Context, _ string, _ string) (kubeClient, error) {
					return client, nil
				},
				IsContainerIgnored: tc.filter.ContainerIgnored,
			}

			containers, complete, mayForget, err := k.EnumerateContainers(t.Context(), 0, false)
			if err != nil {
				t.Fatalf("EnumerateContainers() error = %v", err)
			}

			// complete is a strict passthrough of the wrapped runtime's own value here (fakePodRuntime
			// always returns true): a POD listing failure never makes the container list itself incomplete.
			if !complete {
				t.Error("EnumerateContainers() complete = false, want true")
			}

			if mayForget != tc.wantMayForget {
				t.Errorf("EnumerateContainers() mayForgetAbsent = %v, want %v", mayForget, tc.wantMayForget)
			}

			if listed := len(containers) == 1; listed != tc.wantListed {
				t.Errorf("EnumerateContainers() returned %d container(s), want listed = %v", len(containers), tc.wantListed)
			}
		})
	}
}

// detailedContainer is a container whose runtime describes its image.
type detailedContainer struct {
	facts.FakeContainer

	details facts.ImageDetails
}

func (c detailedContainer) ImageDetails(context.Context) (facts.ImageDetails, error) {
	return c.details, nil
}

// The inventory asserts facts.ImageDetailer on the containers the runtime lists: a pod's
// container must still describe its image through the runtime behind it.
func TestWrappedContainerImageDetails(t *testing.T) {
	t.Parallel()

	want := facts.ImageDetails{ImageID: "sha256:abc", RepoDigests: []string{"nginx@sha256:def"}}

	var wrapped facts.Container = wrappedContainer{Container: detailedContainer{details: want}}

	detailer, ok := wrapped.(facts.ImageDetailer)
	if !ok {
		t.Fatal("a wrapped container is not an ImageDetailer")
	}

	got, err := detailer.ImageDetails(t.Context())
	if diff := cmp.Diff(want, got); err != nil || diff != "" {
		t.Errorf("ImageDetails() err = %v, (-want +got):\n%s", err, diff)
	}

	// A runtime that cannot describe its images: told apart from a failure.
	plain := wrappedContainer{Container: facts.FakeContainer{}}
	if _, err := plain.ImageDetails(t.Context()); !errors.Is(err, facts.ErrNoImageDetails) {
		t.Errorf("ImageDetails() of a plain container: err = %v, want ErrNoImageDetails", err)
	}
}

// Test the container log path on Docker and ContainerD runtimes.
func TestContainerLogPath(t *testing.T) {
	containerWithContainerD := wrappedContainer{
		Container: facts.FakeContainer{
			FakeID:            "k8s.io/e00f87ac94cffd0bf7e79c2605e97ed2df3ad3bc65b3abfafbc7df57a218f6d9",
			FakeContainerName: "k8s_rabbitmq_rabbitmq-labels-74cfb594d8-cgbzn_default",
			FakePodName:       testPodRabbitmqLabels,
			FakePodNamespace:  defaultNamespace,
		},
	}

	containerWithDocker := wrappedContainer{
		Container: facts.FakeContainer{
			FakeID:            "e00f87ac94cffd0bf7e79c2605e97ed2df3ad3bc65b3abfafbc7df57a218f6d9",
			FakeContainerName: "k8s_rabbitmq_rabbitmq-labels-74cfb594d8-cgbzn_default_173e7224-1fef-485d-bb72-30d45e46a551_0",
			FakePodName:       testPodRabbitmqLabels,
			FakePodNamespace:  defaultNamespace,
		},
	}

	const expectedPath = "/var/log/containers/rabbitmq-labels-74cfb594d8-cgbzn_default_rabbitmq-e00f87ac94cffd0bf7e79c2605e97ed2df3ad3bc65b3abfafbc7df57a218f6d9.log"

	if containerWithContainerD.LogPath() != expectedPath {
		t.Fatalf("Expected %s, got %s", expectedPath, containerWithContainerD.LogPath())
	}

	if containerWithDocker.LogPath() != expectedPath {
		t.Fatalf("Expected %s, got %s", expectedPath, containerWithContainerD.LogPath())
	}
}

func TestClusterMetrics(t *testing.T) {
	const (
		mockDir     = "testdata/cluster_metrics"
		metricFile  = mockDir + "/metrics.txt"
		clusterName = "my_cluster"
	)

	mockClient, err := newKubernetesMock(mockDir)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Date(2022, time.April, 1, 0, 0, 0, 0, time.UTC)

	gotPoints, err := getGlobalMetrics(t.Context(), mockClient, now, clusterName)
	if err != nil {
		t.Fatal(err)

		return
	}

	// Write points to file (useful to update this test).
	// for _, point := range gotPoints {
	// 	// Delete cluster meta label that will be dropped during conversion.
	// 	delete(point.Labels, types.LabelMetaKubernetesCluster)
	// }
	// mfs := model.MetricPointsToFamilies(gotPoints)
	// fd, _ := os.OpenFile(metricFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o750)
	// enc := expfmt.NewEncoder(fd, expfmt.NewFormat(expfmt.TypeTextPlain))
	// for _, mf := range mfs {
	// 	enc.Encode(mf)
	// }
	// fd.Close()

	// Read expected metrics from a file.
	f, err := os.Open(metricFile)
	if err != nil {
		t.Fatal(err)
	}

	parser := expfmt.NewTextParser(prometheusModel.LegacyValidation)

	expectedMfsMap, err := parser.TextToMetricFamilies(f)
	if err != nil {
		t.Fatal(err)
	}

	expectedMfs := make([]*dto.MetricFamily, 0, len(expectedMfsMap))
	for _, mf := range expectedMfsMap {
		expectedMfs = append(expectedMfs, mf)
	}

	expectedPoints := model.FamiliesToMetricPoints(now, expectedMfs, true)

	// Add the cluster meta label.
	for _, point := range expectedPoints {
		point.Labels[types.LabelMetaKubernetesCluster] = clusterName
	}

	// Sort points by their labels.
	lessFunc := func(x, y types.MetricPoint) bool {
		return types.LabelsToText(x.Labels) < types.LabelsToText(y.Labels)
	}

	if diff := cmp.Diff(expectedPoints, gotPoints, cmpopts.SortSlices(lessFunc)); diff != "" {
		t.Fatalf("Didn't get expected points:\n%s", diff)
	}
}

func TestNodeAllocatablePoints(t *testing.T) {
	now := time.Date(2022, time.April, 1, 0, 0, 0, 0, time.UTC)

	node := &corev1.Node{
		Status: corev1.NodeStatus{
			Allocatable: corev1.ResourceList{
				corev1.ResourceCPU:              resource.MustParse("4"),
				corev1.ResourceMemory:           resource.MustParse("8Gi"),
				corev1.ResourcePods:             resource.MustParse("110"),
				corev1.ResourceEphemeralStorage: resource.MustParse("50Gi"),
			},
		},
	}

	want := map[string]float64{
		"kubernetes_cpu_allocatable":               4,
		"kubernetes_memory_allocatable":            8 * 1024 * 1024 * 1024,
		"kubernetes_pods_allocatable":              110,
		"kubernetes_ephemeral_storage_allocatable": 50 * 1024 * 1024 * 1024,
	}

	got := nodeAllocatablePoints(node, now)

	if len(got) != len(want) {
		t.Fatalf("got %d points, want %d", len(got), len(want))
	}

	for _, point := range got {
		name := point.Labels[types.LabelName]

		wantValue, ok := want[name]
		if !ok {
			t.Errorf("unexpected metric %q", name)

			continue
		}

		if point.Value != wantValue {
			t.Errorf("metric %q = %v, want %v", name, point.Value, wantValue)
		}

		if !point.Time.Equal(now) {
			t.Errorf("metric %q time = %v, want %v", name, point.Time, now)
		}

		if len(point.Labels) != 1 {
			t.Errorf("metric %q has labels %v, want only __name__", name, point.Labels)
		}
	}
}

func TestGenericReplicas(t *testing.T) {
	now := time.Date(2022, time.April, 1, 0, 0, 0, 0, time.UTC)

	makePod := func(apiVersion, kind, ownerName, namespace string, ready bool) corev1.Pod {
		status := corev1.ConditionFalse
		if ready {
			status = corev1.ConditionTrue
		}

		return corev1.Pod{
			Namespace: namespace,
			OwnerReferences: []metav1.OwnerReference{
				{APIVersion: apiVersion, Kind: kind, Name: ownerName},
			},
			Status: corev1.PodStatus{
				Conditions: []corev1.PodCondition{
					{Type: corev1.PodReady, Status: status},
				},
			},
		}
	}

	cache := kubeCache{
		pods: []corev1.Pod{
			// Operator CRD with a scale subresource: ready aggregated, desired from scale.
			makePod("kafka.strimzi.io/v1beta2", "Kafka", "my-cluster", "data", true),
			makePod("kafka.strimzi.io/v1beta2", "Kafka", "my-cluster", "data", false),
			// Operator CRD without a scale subresource: only ready is emitted.
			makePod("example.com/v1", "Foo", "foo1", "default", true),
			// Handled by workloadReplicas / not a replica controller: skipped.
			makePod("apps/v1", "Deployment", "web", "default", true),
			makePod("batch/v1", "Job", "import", "default", true),
		},
	}

	mockClient := &mockKubernetesClient{
		// The Kafka CRD lets genericReplicas resolve the "kafkas" resource for the scale lookup.
		// Foo has no CRD, so its desired can't be resolved (only ready is emitted).
		crds: apiextv1.CustomResourceDefinitionList{
			Items: []apiextv1.CustomResourceDefinition{
				{
					Spec: apiextv1.CustomResourceDefinitionSpec{
						Group: "kafka.strimzi.io",
						Names: apiextv1.CustomResourceDefinitionNames{Kind: "Kafka", Plural: "kafkas"},
					},
				},
			},
		},
		scales: map[string]int32{"kafkas/data/my-cluster": 3},
	}

	got := genericReplicas(t.Context(), mockClient, cache, now)

	// Index points by "metric|owner_kind|owner_name|namespace" -> value.
	type key struct{ name, kind, owner, ns string }

	gotMap := make(map[key]float64, len(got))

	for _, point := range got {
		gotMap[key{
			name:  point.Labels[types.LabelName],
			kind:  point.Labels[types.LabelOwnerKind],
			owner: point.Labels[types.LabelOwnerName],
			ns:    point.Labels[types.LabelNamespace],
		}] = point.Value
	}

	want := map[key]float64{
		{metricNameReplicasReady, "kafka", "my-cluster", "data"}:   1,
		{metricNameReplicasDesired, "kafka", "my-cluster", "data"}: 3,
		{metricNameReplicasReady, "foo", "foo1", "default"}:        1,
	}

	if diff := cmp.Diff(want, gotMap); diff != "" {
		t.Fatalf("unexpected generic replicas points (-want +got):\n%s", diff)
	}
}

func TestHPAMetrics(t *testing.T) {
	t.Parallel()

	now := time.Date(2022, time.April, 1, 0, 0, 0, 0, time.UTC)

	// condAge builds a condition whose state transitioned `age` ago (drives the grace period).
	condAge := func(t autoscalingv2.HorizontalPodAutoscalerConditionType, status corev1.ConditionStatus, reason string, age time.Duration) autoscalingv2.HorizontalPodAutoscalerCondition {
		return autoscalingv2.HorizontalPodAutoscalerCondition{
			Type:               t,
			Status:             status,
			Reason:             reason,
			Message:            reason,
			LastTransitionTime: metav1.Time{Time: now.Add(-age)},
		}
	}

	// cond is a long-standing condition (well past the grace period).
	cond := func(t autoscalingv2.HorizontalPodAutoscalerConditionType, status corev1.ConditionStatus, reason string) autoscalingv2.HorizontalPodAutoscalerCondition {
		return condAge(t, status, reason, time.Hour)
	}

	makeHPA := func(name, targetKind, targetName string, minReplicas *int32, maxReplicas int32, conds ...autoscalingv2.HorizontalPodAutoscalerCondition) autoscalingv2.HorizontalPodAutoscaler {
		return autoscalingv2.HorizontalPodAutoscaler{
			Name: name, Namespace: "prod",
			Spec: autoscalingv2.HorizontalPodAutoscalerSpec{
				ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{Kind: targetKind, Name: targetName},
				MinReplicas:    minReplicas,
				MaxReplicas:    maxReplicas,
			},
			Status: autoscalingv2.HorizontalPodAutoscalerStatus{Conditions: conds},
		}
	}

	two := int32(2)

	cache := kubeCache{
		hpas: []autoscalingv2.HorizontalPodAutoscaler{
			// Healthy HPA, not limited.
			makeHPA(
				"web", "Deployment", "Web", &two, 10,
				cond(autoscalingv2.AbleToScale, corev1.ConditionTrue, "ReadyForNewScale"),
				cond(autoscalingv2.ScalingActive, corev1.ConditionTrue, "ValidMetricFound"),
				cond(autoscalingv2.ScalingLimited, corev1.ConditionFalse, "DesiredWithinRange"),
			),
			// Pinned at max, and metrics unavailable => Critical. minReplicas unset => defaults to 1.
			makeHPA(
				"api", "Deployment", "api", nil, 5,
				cond(autoscalingv2.AbleToScale, corev1.ConditionTrue, "ReadyForNewScale"),
				cond(autoscalingv2.ScalingActive, corev1.ConditionFalse, "FailedGetResourceMetric"),
				cond(autoscalingv2.ScalingLimited, corev1.ConditionTrue, "TooManyReplicas"),
			),
			// Scaling intentionally disabled (target at 0 replicas) => Warning.
			makeHPA(
				"worker", "StatefulSet", "worker", &two, 8,
				cond(autoscalingv2.ScalingActive, corev1.ConditionFalse, hpaReasonScalingDisabled),
			),
			// Metrics unavailable but only just now (rollout in progress) => still OK, within grace.
			makeHPA(
				"deploying", "Deployment", "deploying", &two, 6,
				cond(autoscalingv2.AbleToScale, corev1.ConditionTrue, "ReadyForNewScale"),
				condAge(autoscalingv2.ScalingActive, corev1.ConditionFalse, "FailedGetResourceMetric", 30*time.Second),
			),
		},
	}

	got := hpaMetrics(cache, now)

	type key struct{ name, kind, owner, ns string }

	values := make(map[key]float64, len(got))
	statuses := make(map[key]types.Status, len(got))

	for _, point := range got {
		k := key{
			name:  point.Labels[types.LabelName],
			kind:  point.Labels[types.LabelOwnerKind],
			owner: point.Labels[types.LabelOwnerName],
			ns:    point.Labels[types.LabelNamespace],
		}
		values[k] = point.Value

		if point.Annotations.Status.CurrentStatus.IsSet() {
			statuses[k] = point.Annotations.Status.CurrentStatus
		}
	}

	wantValues := map[key]float64{
		{metricNameHPAMinReplicas, "deployment", "web", "prod"}:          2,
		{metricNameHPAMaxReplicas, "deployment", "web", "prod"}:          10,
		{metricNameHPAScalingLimited, "deployment", "web", "prod"}:       0,
		{metricNameHPAStatus, "deployment", "web", "prod"}:               float64(types.StatusOk.NagiosCode()),
		{metricNameHPAMinReplicas, "deployment", "api", "prod"}:          1,
		{metricNameHPAMaxReplicas, "deployment", "api", "prod"}:          5,
		{metricNameHPAScalingLimited, "deployment", "api", "prod"}:       1,
		{metricNameHPAStatus, "deployment", "api", "prod"}:               float64(types.StatusCritical.NagiosCode()),
		{metricNameHPAMinReplicas, "statefulset", "worker", "prod"}:      2,
		{metricNameHPAMaxReplicas, "statefulset", "worker", "prod"}:      8,
		{metricNameHPAScalingLimited, "statefulset", "worker", "prod"}:   0,
		{metricNameHPAStatus, "statefulset", "worker", "prod"}:           float64(types.StatusWarning.NagiosCode()),
		{metricNameHPAMinReplicas, "deployment", "deploying", "prod"}:    2,
		{metricNameHPAMaxReplicas, "deployment", "deploying", "prod"}:    6,
		{metricNameHPAScalingLimited, "deployment", "deploying", "prod"}: 0,
		{metricNameHPAStatus, "deployment", "deploying", "prod"}:         float64(types.StatusOk.NagiosCode()),
	}

	if diff := cmp.Diff(wantValues, values); diff != "" {
		t.Fatalf("unexpected HPA metric values (-want +got):\n%s", diff)
	}

	wantStatuses := map[key]types.Status{
		{metricNameHPAStatus, "deployment", "web", "prod"}:       types.StatusOk,
		{metricNameHPAStatus, "deployment", "api", "prod"}:       types.StatusCritical,
		{metricNameHPAStatus, "statefulset", "worker", "prod"}:   types.StatusWarning,
		{metricNameHPAStatus, "deployment", "deploying", "prod"}: types.StatusOk,
	}

	if diff := cmp.Diff(wantStatuses, statuses); diff != "" {
		t.Fatalf("unexpected HPA status annotations (-want +got):\n%s", diff)
	}
}
