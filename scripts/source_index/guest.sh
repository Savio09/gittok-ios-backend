#!/bin/sh
set -eu
cd /tmp/gittok-static
# The wheels are verified offline. The project itself is never installed.
python3 -I -m pip --isolated install --disable-pip-version-check --no-index --no-deps --require-hashes --target /opt/gittok-index --find-links . -r requirements.txt >&2
mkdir -p /opt/gittok-git
gzip -dc git.gz > /opt/gittok-git/git
chmod 755 /opt/gittok-git/git
/opt/gittok-git/git --version >&2
mkdir -p /tmp/gittok-index-work
chown 65534:65534 /tmp/gittok-index-work
chmod 755 /tmp/gittok-static
chmod 644 source.bundle index_python.py lesson_facts.py setup_agent.py
# A read-only installation and a network namespace without external interfaces separate the analyzer from the host.
exec timeout 240 unshare --net --pid --fork --kill-child --mount-proc setpriv --reuid=65534 --regid=65534 --clear-groups env -i HOME=/tmp/gittok-index-work PATH=/opt/gittok-git:/usr/bin:/bin GIT_EXEC_PATH=/opt/gittok-git LANG=C.UTF-8 /bin/sh -eu -c '
    cd "$HOME"
    git init --template= --quiet checkout
    cd checkout
    # The uploaded bundle contains the complete selected tree and may omit parent history.
    printf "%s\n" "$1" > .git/shallow
    git bundle unbundle /tmp/gittok-static/source.bundle >&2
    git -c core.hooksPath=/dev/null checkout --quiet --detach "$1"
    cd "$HOME"
    /usr/bin/python3 -I -c "import sys,runpy; sys.path.insert(0, \"/tmp/gittok-static\"); sys.path.insert(0, \"/opt/gittok-index\"); sys.argv=sys.argv[1:]; runpy.run_path(sys.argv[0],run_name=\"__main__\")" /tmp/gittok-static/index_python.py "$HOME/checkout" "$1" "$HOME/index.json"
' sh "$1"
