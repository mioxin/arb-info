# Turns the job "migrate" that is in the cluster into a job "migrate-down",
# which takes the database back to the version $version. See "Go back to an
# older version" in README.md.
if $version | test("^[1-9][0-9]*$") | not then error("the version must be the number of a migration") else . end |
{
    apiVersion, kind, metadata: {name: "migrate-down"},
    spec: (.spec
        # Kubernetes sets these for each job.
        | del(.selector, .template.metadata.labels["controller-uid", "job-name",
            "batch.kubernetes.io/controller-uid", "batch.kubernetes.io/job-name"])
        | .template.spec.containers[0].args = ["down-to", $version])
}
