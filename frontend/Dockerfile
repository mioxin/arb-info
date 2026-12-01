FROM busybox:1.37.0-musl
COPY dist/ /www/
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["httpd", "-f", "-p", "8080", "-h", "/www"]
