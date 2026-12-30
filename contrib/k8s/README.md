# Kubernetes deployment

The files here run a city on Kubernetes: the agent and controller images
(`Dockerfile.base`, `Dockerfile.agent`, `Dockerfile.controller`), the Dolt
server that holds the city's beads stores (`dolt-statefulset.yaml`,
`dolt-service.yaml`), and the RBAC the controller needs. Deploy and manage the
controller with `contrib/session-scripts/gc-controller-k8s`.

The city's beads live on the Dolt StatefulSet's volume (the `dolt-data` claim,
`dolt-data-dolt-0` for the one replica), not in the controller pod: the
controller's `/city` is an `emptyDir` that `deploy` fills from your city
directory each time.

## Upgrading to an image with a newer bd

The agent image builds bd from source at the version `Dockerfile.agent` pins
(`BD_VERSION`), and the controller image is built on it. An image whose bd is
a newer release series than the one that served your stores, such as bd 1.4
after bd 1.3, needs the stores migrated by bd's schema migration before it can
serve them. The migration is one-way: afterwards bd 1.3.x, and every image
that carries it, refuse the stores, and going back means restoring a backup.
Gas City never runs the migration. Started on stores at the earlier schema,
`gc start` in the new controller refuses and prints the steps, and the
container restarts into the same refusal.

Take the upgrade in one sitting:

1. Stop the controller and the agents, so nothing runs bd against the stores:

   ```bash
   contrib/session-scripts/gc-controller-k8s stop
   kubectl -n gc delete pod -l app=gc-agent
   ```

2. Back up the Dolt volume while the server is stopped. Scale the StatefulSet
   down, take a `VolumeSnapshot` of `dolt-data-dolt-0` (or copy
   `/var/lib/dolt` out through a helper pod that mounts the claim), check the
   copy holds every database, and scale it back up:

   ```bash
   kubectl -n gc scale statefulset dolt --replicas=0
   # snapshot or copy dolt-data-dolt-0 here
   kubectl -n gc scale statefulset dolt --replicas=1
   ```

   The copy is your only way back to the earlier bd.

3. Build the new images and deploy the controller held before `gc start`.
   The pod initializes `/city` and waits:

   ```bash
   make docker-base docker-agent docker-controller
   GC_K8S_HOLD_START=1 contrib/session-scripts/gc-controller-k8s deploy <city-path>
   ```

4. Migrate each store, the city's and each rig's, from the held pod: run the
   per-store command that step 5 of "Beads 1.4" in
   `docs/getting-started/installation.md` gives for a store on a direct or
   gc-managed Dolt server, through `kubectl -n gc exec gc-controller --`, with
   `/city` as the city. The held deploy prints the same commands. Do not set
   `BD_ALLOW_MIGRATE` or `BD_IGNORE_SCHEMA_SKEW` in the controller's
   environment.

5. Start the controller:

   ```bash
   contrib/session-scripts/gc-controller-k8s start <city-path>
   ```

### Keeping the earlier bd until you migrate

Until you can take that window, build the agent image with the bd the
previous image carried. This gc then serves the stores through that bd's CLI,
since its native store only runs beside a bd of its own release series, and
nothing is migrated. For bd 1.3.2:

```bash
docker build -f contrib/k8s/Dockerfile.agent -t gc-agent:latest \
  --build-arg BD_VERSION=v1.3.2 \
  --build-arg BD_SOURCE_REF=9b65b9e198acbcc98e7fd3a87a5d55baa065a572 \
  --build-arg BD_SOURCE_SHA256=f176a649d688893026de5a7f4b74af51cf7737ad69fd4fcde3295b123407928f \
  --build-arg BD_BUILD=9b65b9e198a .
make docker-controller
```

Then upgrade with the steps above when you are ready.
