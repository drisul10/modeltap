# PHP and composer for the PHP SDK contract suite. `make -C contract php-image` builds it.
FROM php:8.5-cli-alpine
COPY --from=composer:2 /usr/bin/composer /usr/bin/composer
