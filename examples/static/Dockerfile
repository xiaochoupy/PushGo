# Build from the repository root with -f examples/static/Dockerfile .
# PushGo project: port: 80, health: /, test_target: test
FROM alpine:3.23 AS test
COPY examples/static/public/ /site/
RUN test -s /site/index.html && grep -q 'PushGo' /site/index.html

FROM nginx:1.28-alpine
COPY --from=test /site/ /usr/share/nginx/html/
