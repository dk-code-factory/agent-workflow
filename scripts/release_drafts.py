"""Find published or draft releases without treating an unreadable list as absence."""
import json
import subprocess


def find_release(repository, tag):
    matches = []
    page = 1
    while True:
        result = subprocess.run(['gh', 'api', 'repos/' + repository +
                                 '/releases?per_page=100&page=' + str(page)],
                                capture_output=True, text=True)
        if result.returncode:
            raise ValueError('cannot inspect release inventory: ' + result.stderr)
        values = json.loads(result.stdout)
        if not isinstance(values, list):
            raise ValueError('invalid release inventory')
        matches.extend(row for row in values if row.get('tag_name') == tag)
        if len(values) < 100:
            break
        page += 1
    if len(matches) > 1:
        raise ValueError('multiple releases use this tag; reconcile them explicitly')
    if not matches:
        return None
    result = subprocess.run(['gh', 'api', 'repos/' + repository + '/releases/' + str(matches[0]['id'])],
                            capture_output=True, text=True)
    if result.returncode:
        raise ValueError('cannot inspect release identity: ' + result.stderr)
    release = json.loads(result.stdout)
    if release.get('id') != matches[0]['id'] or release.get('tag_name') != tag:
        raise ValueError('release identity changed')
    return release
