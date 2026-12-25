import base from "./playwright.config";

// make qa-k8s: the same settings, against the services in the test cluster.
export default { ...base, testMatch: "cluster.k8s.ts" };
