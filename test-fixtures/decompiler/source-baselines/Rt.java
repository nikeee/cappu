@java.lang.annotation.Retention(java.lang.annotation.RetentionPolicy.RUNTIME)
@interface Rt {

  public abstract java.lang.String value();

  public abstract int n() default 0;

  public abstract long l() default 0L;

  public abstract double d() default 0.0;

  public abstract boolean b() default false;

  public abstract java.lang.Class c() default java.lang.Object.class;

  public abstract java.lang.annotation.ElementType
      e() default java.lang.annotation.ElementType.TYPE;

  public abstract java.lang.String[] arr() default {};

  public abstract Cl nested() default @Cl(x = 0);
}
