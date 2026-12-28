#!/bin/sh
# CGI program of the webhook receiver: appends the message to the file of its
# sender, which the query string names.
case $QUERY_STRING in shipped | fast) ;; *) printf 'Status: 404 Not Found\r\n\r\n'; exit ;; esac
message=$(head -c "$CONTENT_LENGTH")
# Two messages at a time must not mix.
exec 9>> "/received/webhook-$QUERY_STRING.jsonl"
flock 9
printf '%s\n' "$message" >&9
printf 'Status: 200 OK\r\n\r\n'
