K8S_DIR = /home/molivi/k8s
BIN_DIR = ./bin

KUBELET_VARIANTS = v1.33.0-std v1.33.0++

all: $(KUBELET_VARIANTS) stinglet

$(KUBELET_VARIANTS):
	git -C $(K8S_DIR) checkout $@ && \
	K8S_BRANCH=$$(git -C $(K8S_DIR) rev-parse --abbrev-ref HEAD) && \
	K8S_COMMIT=$$(git -C $(K8S_DIR) rev-parse --short HEAD) && \
	go build \
	  -ldflags="-X main.Version=$${K8S_BRANCH}@$${K8S_COMMIT}" \
	  -o $(BIN_DIR)/sim-$${K8S_BRANCH}

stinglet:
	git -C $(K8S_DIR) checkout stinglet && \
	K8S_BRANCH=$$(git -C $(K8S_DIR) rev-parse --abbrev-ref HEAD) && \
	K8S_COMMIT=$$(git -C $(K8S_DIR) rev-parse --short HEAD) && \
	go build -tags stinglet \
	  -ldflags="-X main.Version=$${K8S_BRANCH}@$${K8S_COMMIT}" \
	  -o $(BIN_DIR)/sim-$${K8S_BRANCH}

# Runs the tests against whichever branch is currently checked out in the K8s fork that go.mod
# points to (it does not check out a branch), with the build tag that matches that branch.
test:
	K8S_MOD_DIR=$$(go list -m -f '{{.Dir}}' k8s.io/kubernetes) && \
	K8S_BRANCH=$$(git -C "$${K8S_MOD_DIR}" rev-parse --abbrev-ref HEAD) && \
	if [ "$${K8S_BRANCH}" = stinglet ]; then TAGS="-tags stinglet"; else TAGS=""; fi && \
	echo "Testing against K8s branch $${K8S_BRANCH} with build tags: $${TAGS:-none}" && \
	go test $${TAGS} -run ^TestPrepareWorkOrDie$$ -v .

clean:
	rm -f $(BIN_DIR)/sim-*

.PHONY: all $(KUBELET_VARIANTS) stinglet test clean
