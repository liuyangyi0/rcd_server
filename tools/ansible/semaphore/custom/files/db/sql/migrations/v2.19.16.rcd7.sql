{{if .Sqlite}}
create table rcd_package_rcd7 (
    project_id integer not null references project(id) on delete cascade,
    id varchar(64) not null,
    component varchar(32) not null,
    release_id varchar(128) not null,
    version varchar(128) not null,
    target varchar(32) not null,
    manifest text not null,
    archive_sha256 varchar(64) not null,
    archive_size bigint not null,
    enabled integer not null default 1,
    revision integer not null default 1,
    uploaded_at varchar(40) not null,
    uploaded_by varchar(255) not null,
    primary key (project_id, id),
    unique (project_id, component, release_id)
);

insert into rcd_package_rcd7 (
    project_id, id, component, release_id, version, target, manifest,
    archive_sha256, archive_size, enabled, revision, uploaded_at, uploaded_by
)
select
    project_id, id, component, release_id, version, target, manifest,
    archive_sha256, archive_size, enabled, revision, uploaded_at, uploaded_by
from rcd_package;

drop table rcd_package;

alter table rcd_package_rcd7 rename to rcd_package;

create index rcd_package_list on rcd_package(project_id, component, uploaded_at);
{{end}}
{{if .Postgresql}}
alter table rcd_package alter column component type varchar(32);
{{end}}
{{if .Mysql}}
alter table rcd_package modify column component varchar(32) not null;
{{end}}
