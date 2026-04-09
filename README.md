# Gateway API Service Discovery

Gateway Service Discovery is a Prometheus service discovery tool that discovers targets
from Kubernetes Gateway API HTTPRoutes. It generates targets in the Prometheus HTTP Service Discovery
format, making it compatible with blackbox_exporter for blackbox monitoring of HTTP endpoints.

## Features

- Discovers HTTPRoutes from Kubernetes Gateway API
- Generates targets in Prometheus HTTP SD format
- Supports label-based filtering of routes
- Extracts protocol and port information from Gateway or ListenerSet parents
- Integrates seamlessly with blackbox_exporter for endpoint probing

## Prerequisites

- Go 1.26 or later
- Kubernetes cluster with Gateway API installed
- Prometheus/VictoriaMetrics server
- blackbox_exporter (for blackbox monitoring)

## Installation

### Building from Source

1. Clone the repository:
   ```bash
   git clone https://github.com/codestation/prometheus-httproute-sd.git
   cd prometheus-httproute-sd
   ```

2. Build the binary:
   ```bash
   go build -o prometheus-httproute-sd .
   ```

### Using Docker

Build the Docker image:
```bash
docker build -t prometheus-httproute-sd .
```

## Configuration

The application can be configured using environment variables:

- `KUBECONFIG`: Path to the Kubernetes configuration file (optional, defaults to in-cluster config)
- `PORT`: Port to run the server on (default: 8080)
- `ROUTE_LABELS`: Comma-separated list of key=value pairs to filter HTTPRoutes by labels (optional)

Example:
```bash
export ROUTE_LABELS="app=myapp,version=v1"
```

## Usage

### Running the Application

#### Locally
```bash
./prometheus-httproute-sd
```

#### In Kubernetes
Deploy using the provided Kustomize manifests:
```bash
kubectl apply -k kustomize/
```

#### Using Docker
```bash
docker run -p 8080:8080 -e KUBECONFIG=/path/to/kubeconfig prometheus-httproute-sd
```

### Prometheus Configuration

Add the following to your Prometheus configuration to use Gateway Service Discovery:

```yaml
scrape_configs:
  - job_name: 'blackbox_http'
    http_sd_configs:
      - url: 'http://prometheus-httproute-sd:8080/targets'
    relabel_configs:
      - source_labels: [__address__]
        target_label: __param_target
      - source_labels: [__param_target]
        target_label: instance
      - target_label: __address__
        replacement: blackbox-exporter:9115  # blackbox_exporter address
```

### blackbox_exporter Configuration

Configure blackbox_exporter to probe the discovered targets:

```yaml
modules:
  http_2xx:
    prober: http
    http:
      method: GET
```

## API Endpoints

- `GET /targets`: Returns target groups in Prometheus HTTP SD format
- `GET /healthz`: Health check endpoint

## Labels

The service discovery adds the following labels to targets:

- `namespace`: Kubernetes namespace of the HTTPRoute
- `route_name`: Name of the HTTPRoute
- `job`: Set to "prometheus-httproute-sd"
- `kubernetes_httproute_label_<key>`: Route labels prefixed with `kubernetes_httproute_label_`

## License

This project is licensed under the MIT License - see the [LICENSE](LICENSE) file for details.
