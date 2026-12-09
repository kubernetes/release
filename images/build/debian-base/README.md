# Kubernetes Debian Base

The Kubernetes debian-base image provides a common base for Kubernetes system images that require
external dependencies (such as `iptables`, `sh`, or anything that is more than a static go-binary).

This image differs from the standard debian image by removing a lot of packages and files that are
generally not necessary in containers. The end result is an image that is just over 40 MB, down from
123 MB.

The image also provides a convenience script `/usr/local/bin/clean-install` that encapsulates the
process of updating apt repositories, installing the packages, and then cleaning up unnecessary
caches & logs.

## Removing Perl

`perl-base` is still part of this image, because many Debian packaging helpers (`addgroup`,
`update-rc.d`, `deb-systemd-helper`, debconf) are Perl scripts. Packages such as `udev` and `rsync`
call them while they are installed, so they cannot be installed without Perl.

Images that do not need Perl at runtime can remove it with `/usr/local/bin/purge-perl`. Run it as
the last step, after all packages are installed:

```dockerfile
RUN clean-install iptables ebtables conntrack && purge-perl
```

After that, `clean-install` and `apt-get install` may fail for packages whose maintainer scripts
need Perl. If an installed package declares a dependency on `perl-base`, `purge-perl` fails instead
of removing it.
