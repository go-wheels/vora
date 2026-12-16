# Request start, before other rewrites. Reserve only this OSS directory.
vora_prefix = 'vora/'
vora_deny_only = false
# Enable only with the domain's Type A URL signing and HLS auto-signing.
vora_type_a = false
# Mirror the host default and require a directory boundary even without a final slash.
vora_prefix = gsub_re(vora_prefix, '^$', 'vora/')
vora_prefix = gsub_re(vora_prefix, '([^/])$', '$1/')
vora_root = concat('/', vora_prefix)

# Look for aliases only to reject them. Never use a decoded URL to authorize.
def vora_reserved(vora_path, vora_dir) {
    if eq(substr(concat(vora_path, '/'), 1, len(vora_dir)), vora_dir) {
        return true
    }
    vora_backslash = tochar(92, 92)
    if match_re(vora_path, concat('%|//|/[.][.]?(/|$)|', vora_backslash)) {
        vora_decoded = url_unescape(url_unescape(vora_path))
        vora_parts = split(gsub_re(vora_decoded, vora_backslash, '/'), '/')
        vora_clean = '/'
        for vora_i, vora_part in vora_parts {
            if eq(vora_part, '..') {
                vora_clean = gsub_re(vora_clean, '[^/]+/$', '')
            } else {
                if and(ne(vora_part, ''), ne(vora_part, '.')) {
                    vora_clean = concat(vora_clean, vora_part, '/')
                }
            }
        }
        return eq(substr(vora_clean, 1, len(vora_dir)), vora_dir)
    }
    return false
}

# Guard both the edge path and the original path without the query string.
vora_original = gsub_re($request_uri, '[?].*$', '')
vora_edge_match = eq(substr(concat($uri, '/'), 1, len(vora_root)), vora_root)
if or(vora_edge_match, vora_reserved(vora_original, vora_root)) {
    add_rsp_header('Cache-Control', 'private, no-store')
    add_rsp_header('Referrer-Policy', 'no-referrer')
    add_rsp_header('X-Content-Type-Options', 'nosniff')
    if or(vora_deny_only, gt(len(vora_prefix), 128), not(match_re(vora_prefix, '^([A-Za-z0-9_-]+/)+$'))) {
        exit(403)
    }
    # CDN validates Type A on the public URL. Keep the Vora HMAC independent.
    vora_ticket = $request_uri
    if vora_type_a {
        vora_ticket = gsub_re($request_uri, '[?]auth_key=[0-9]{10}-[0-9a-zA-Z]+-0-[0-9a-f]{32}$', '')
        if eq(vora_ticket, $request_uri) {
            exit(403)
        }
    }
    if or(ne($scheme, 'https'), ne($host, 'REPLACE_HOST'), ne($uri, vora_ticket)) {
        exit(403)
    }
    if not(or(eq($request_method, 'GET'), eq($request_method, 'HEAD'))) {
        exit(403)
    }
    pattern = concat('^', vora_root, 'v1/([A-Za-z0-9_-]{1,32})/([0-9]{10})/([0-9a-f]{64})/(original|cover|vod)/([0-9a-f]{32})([a-z0-9/._]{1,361})$')
    if not(match_re(vora_ticket, pattern)) {
        exit(403)
    }
    fields = capture_re(vora_ticket, pattern)
    kid = get(fields, 1)
    exp = get(fields, 2)
    signature = get(fields, 3)
    scope = get(fields, 4)
    ref = get(fields, 5)
    path = get(fields, 6)
    if not(gt(tonumber(exp), now())) {
        exit(403)
    }
    # Set both previous values only during a key rotation.
    previous_kid = ''
    previous_secret = ''
    current_kid = 'REPLACE_KEY_ID'
    secret = 'REPLACE_SECRET'
    if ne(kid, current_kid) {
        if ne(kid, previous_kid) {
            exit(403)
        }
        secret = previous_secret
    }
    # Both IDs are public during rotation.
    if or(eq(secret, current_kid), eq(secret, previous_kid), not(match_re(secret, '^[A-Za-z0-9_-]{32,128}$'))) {
        exit(403)
    }
    message = concat($host, '|v1|', kid, '|', exp, '|', vora_prefix, '|', scope, '|', ref)
    if eq(scope, 'original') {
        if not(match_re(path, '^/([0-9a-f]{2}){1,180}$')) {
            exit(403)
        }
        message = concat(message, path)
    }
    if ne(tohex(hmac(secret, message, 'sha256')), signature) {
        exit(403)
    }
    if eq(scope, 'vod') {
        if not(match_re(path, '^/(master[.]m3u8|v[0-2]/(index[.]m3u8|[0-9]{6}[.]ts))$')) {
            exit(403)
        }
    }
    if eq(scope, 'cover') {
        if ne(path, '.jpg') {
            exit(403)
        }
    }
    if eq(scope, 'original') {
        # Percent-encode every UTF-8 byte. No untrusted text enters the header template.
        encoded_name = gsub_re(substr(path, 2, len(path)), '([0-9a-f]{2})', '%$1')
        disposition = concat('attachment; filename=download; filename*=UTF-8', tochar(39, 39), encoded_name)
        if not(add_rsp_header('Content-Disposition', disposition)) {
            exit(403)
        }
        # Never forward a logical asset name to the origin or shared cache.
        path = ''
    }
    rewrite(concat(vora_root, scope, '/', ref, path), 'enhance_break')
    return true
} else {
    return false
}
