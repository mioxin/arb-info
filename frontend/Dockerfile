FROM alpine:3.24.4
RUN apk add --no-cache busybox-extras
COPY dist/ /www/
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/bin/busybox-extras", "httpd", "-f", "-p", "8080", "-h", "/www"]
