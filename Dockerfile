# Stage-2 runtime packages a clean-checkout static build for the target architecture.
FROM scratch
ARG SERVICE
COPY --chmod=0555 build/${SERVICE} /service
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/service"]
